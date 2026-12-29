import { runSync, type Steps } from "./execution.ts";
import { float32FromText } from "./float_input.ts";
import { decodeUtf8Text } from "./utf8_text.ts";
import { evalSubscriptSteps } from "./eval_ops.ts";
import { checkArraySize } from "./array_shape.ts";
import type {
  EvalEnv,
  FloatConv,
  InitResult,
  JsonDefaults,
  JsonGetOp,
  RExpr,
  ResolvedType,
  ScalarFuncName,
} from "./executor.ts";
import type { Row } from "./storage.ts";
import type { ColType } from "./catalog.ts";
import { characterCost, type Meter, smallMultiples } from "./cost.ts";
import type { ThreeValued, Unfetched, Value } from "./value.ts";
import { codePointCount } from "./memsize.ts";
import { resolveUnfetchedSelfSteps, stringPayload } from "./format.ts";
import { md5Hex, sha2Digest } from "./digest.ts";
import {
  toCharInterval,
  toCharTimestamp,
  toCharTimestamptz,
  toDateText,
  toTimestampFloat,
  toTimestampText,
} from "./formatting.ts";
import { toCharDecimal, toCharFloat, toCharInt, toNumberText } from "./formatting_num.ts";
import {
  arrayOutZoned,
  recordOutZoned,
  arrayValue,
  bpcharTrim,
  bpcharValue,
  stringPair,
  boolAnd,
  isTrue,
  boolNot,
  boolOr,
  boolValue,
  bufferedPayloadLen,
  byteaValue,
  compositeValue,
  dateValue,
  timeValue,
  decimalValue,
  eq3,
  float32Value,
  floatTotalCmp,
  float64Value,
  from3,
  gt3,
  intValue,
  intervalValue,
  isNullTest,
  jsonPathValue,
  jsonValue,
  jsonbValue,
  lt3,
  notDistinctFrom,
  nullValue,
  render as renderValue,
  textValue,
  timestampValue,
  timestamptzValue,
  zoneRenderCount,
} from "./value.ts";
import { parseNameText } from "./parser.ts";
import {
  adjustIntervalTypmod,
  castArrayTypmod,
  bpcharCastToLen,
  coerceForStore,
  floatInputOutOfRange,
  floatUnderflow,
} from "./store.ts";
import { COSTS } from "./costs.ts";
import { makeDate } from "./date.ts";
import { makeTime, timeOfDay } from "./time.ts";
import {
  I64_MIN,
  applyJsonBehaviorSteps,
  buildNestedArray,
  chargeOutput,
  chrText,
  growthResult,
  jsonbPrettyText,
  coerceCaseValue,
  coerceDecimal,
  coerceStringToArray,
  coerceRecordTextToValue,
  collatedArrayCmp,
  collatedCmp,
  countNulls,
  decodeText,
  encodeBytea,
  dateClockValue,
  dateMidnightMicros,
  arrayToStringValue,
  evalArrayFunc,
  evalDateArith,
  evalTimeArith,
  evalDateConvert,
  evalJsonSqlResultSteps,
  evalJsonpath,
  evalRangeCtor,
  evalEnumFunc,
  evalRangeFunc,
  evalRangeOp,
  evalRangeSetOp,
  f64ToMicros,
  gcdBigint,
  gcdDecimalValue,
  inMembership,
  initcapAscii,
  isSqljsonError,
  jsonArgNode,
  jsonArgShape,
  jsonPredKindMatches,
  jsonpathContextNode,
  lcmBigint,
  lcmDecimalValue,
  leftChars,
  minScaleOf,
  objectKeyNull,
  overflow,
  padChars,
  parseBoolLiteral,
  parseDecimalLiteral,
  parseFloatLiteral,
  parseIntLiteral,
  quoteIdentText,
  likeEscapeText,
  quoteLiteralText,
  regexpCaptureArrays,
  regexpReplaceText,
  repeatText,
  replaceText,
  rexprIsConstant,
  rightChars,
  splitPart,
  substrBytes,
  substrChars,
  getByte,
  setByte,
  getBit,
  setBit,
  overlayChars,
  overlayBytes,
  trimBytes,
  positionBytes,
  translateChars,
  trimChars,
  truncateToChars,
  typeError,
  utf8ByteLength,
  valueToOptTextArray,
  jsonTextPathArg,
  arraySubquery,
  widthBucketErr,
  widthBucketFloat,
  widthBucketNumeric,
} from "./executor.ts";
import {
  inRange,
  isBool,
  isDecimal,
  isFloat,
  isInteger,
  isInterval,
  isText,
  isBpchar,
} from "./types.ts";
import {
  age,
  ageRejectInfinite,
  intervalAdd,
  intervalNeg,
  intervalSub,
  justifyDays,
  justifyHours,
  justifyInterval,
  makeInterval,
  intervalScale,
  parseInterval,
  tsDiff,
  tsShift,
  tsShiftZoned,
  tsShiftZoneConsults,
} from "./interval.ts";
import { Decimal, workDiv, workLinear, workLinearInt, workMod, workMul } from "./decimal.ts";
import type { Interval } from "./interval.ts";
import { type EngineError, engineError } from "./errors.ts";
import {
  checkHostResult,
  coerceSigArg,
  type HostCallFrame,
  type HostFuncEntry,
} from "./extension.ts";
import { checkGenericResult } from "./host_signature.ts";
import { convertMembershipValues, evalHostArrayCast, hostTextIn } from "./host_resolve.ts";
import {
  BYTEA_HOST,
  type HostTypeEntry,
  UUID_HOST,
  hostOutput,
  isByteaValue,
  parseTypeInput,
  parseTypeInputIn,
  uuidHostValue,
} from "./host_type.ts";
import { evalHostTypmod, evalHostTypmodInput } from "./host_typmod.ts";
import { kernelHostInt, kernelRangeError, kregOf } from "./engine_kernel.ts";
import {
  NO_VARS,
  type PassingVar,
  type Vars as JsonPathVars,
  checkVarsObject,
  compileMetered as jsonPathCompileMetered,
  evalPath as jsonPathEval,
  passingVars,
} from "./jsonpath.ts";
import { not3, or3, valueCmp } from "./window.ts";
import type { JsonMember, JsonNode } from "./json.ts";
import {
  arrayLength as jsonArrayLength,
  checkDepth as jsonCheckDepth,
  checkTextDepth as jsonCheckTextDepth,
  concat as jsonConcatKernel,
  contains as jsonContainsKernel,
  deleteIndex as jsonDeleteIndex,
  deleteKey as jsonDeleteKey,
  deleteKeys as jsonDeleteKeys,
  deletePath as jsonDeletePathKernel,
  badNullValueTreatment as jsonBadNullValueTreatment,
  nullValueRaised as jsonNullValueRaised,
  getField,
  getRootIndex,
  getPath,
  pathStepIndex,
  verbatimGet,
  verbatimToText,
  verbatimWhole,
  type VerbatimStep,
  hasDuplicateKeys as jsonHasDuplicateKeys,
  hasKey as jsonHasKeyKernel,
  insertPath as jsonInsertPathKernel,
  jsonCompactOut,
  jsonbIn,
  jsonbOut,
  makeObject as jsonMakeObject,
  nodeToText,
  isContainer as isJsonContainer,
  checkJsonEscapes,
  parsePreservingJson,
  parseShapeJson,
  setPath as jsonSetPathKernel,
  stripNulls as jsonStripNulls,
  typeofName as jsonTypeofName,
  writeJsonString,
} from "./json.ts";
import { type Collation, foldCase, foldLowerSimple } from "./collation.ts";
import {
  compileRegex,
  compileSimilar,
  compileSimilarMatcher,
  cpSlice,
  foldRegexPattern,
  codePointsOf,
  regexIsMatch,
  regexNinst,
  regexpCount,
  regexpNthMatch,
  regexSlot,
  regexpSplitPieces,
  similarNinst,
  similarSubstringSpan,
  similarToEscape,
} from "./regex.ts";
import type { RegexProgram, SimilarMatcher } from "./regex.ts";
import { NEG_INFINITY, POS_INFINITY, makeTimestamp } from "./timestamp.ts";
import {
  instantToLocalMicros,
  localToInstantMicros,
  offsetAtRef,
  renderTimestamptzIn,
  resolveMakeTimestamptzZone,
  resolveZone,
} from "./timezone.ts";
import {
  canonicalField,
  dateTruncInterval,
  dateTruncMicros,
  datePartJulian,
  extractField,
  extractPart,
  lowerUnit,
} from "./datetime_fn.ts";
import type { ZoneRef } from "./timezone.ts";
import type { ExtractSrc } from "./datetime_fn.ts";
import { uuidExtractTimestampMicros, uuidExtractVersion } from "./uuid.ts";
import { evalBitwise, isBitwiseFunc } from "./kernels.ts";
import { textVariadic } from "./text_build.ts";
import type { BinaryOp } from "./ast.ts";
import type { DecimalTypmod, ScalarType, TemporalTypmod } from "./types.ts";
import { builtinTier } from "./reserved_tier.ts";
import {
  arrayToJson,
  compositeToJson,
  datumToJson,
  datumToJsonb,
  jsonKeyText,
} from "./row_json.ts";
// passingBindings evaluates a resolved PASSING clause into its jsonpath variables
// (json-sql-functions.md §5.4): each value as a jsonb item (SQL NULL is JSON null), ordered for lookup
// by passingVars. resolveJsonPassing converts every other type to jsonb.
export function* passingBindingsSteps(
  exprs: RExpr[],
  names: string[],
  row: Row,
  env: EvalEnv,
  m: Meter,
): Steps<PassingVar[]> {
  const bindings: { name: string; value: JsonNode }[] = [];
  for (let i = 0; i < exprs.length; i++) {
    const v = yield* evalExprSteps(exprs[i]!, row, env, m);
    let node: JsonNode;
    switch (v.kind) {
      case "null":
        node = { kind: "null" };
        break;
      case "bool":
        node = { kind: "bool", value: v.value };
        break;
      case "int":
        node = { kind: "number", dec: Decimal.fromBigInt(v.int) };
        break;
      case "decimal":
        node = { kind: "number", dec: v.dec };
        break;
      case "f32":
      case "f64":
        if (!Number.isFinite(v.value)) {
          throw engineError(
            "feature_not_supported",
            "a NaN or infinite float PASSING value is not supported yet",
          );
        }
        node = {
          kind: "number",
          dec:
            v.kind === "f32"
              ? Decimal.fromFloat32FltDig(v.value)
              : Decimal.fromFloat64DblDig(v.value),
        };
        break;
      case "text":
        node = { kind: "string", value: v.text };
        break;
      case "jsonb":
        node = v.node;
        break;
      case "host":
        // FORMAT JSON on a bytea value (the only host value kept here: every other converts to jsonb
        // at resolve): UTF-8 encoded JSON text, parsed as the text cast does.
        m.charge(COSTS.operatorEval);
        node = jsonbIn(decodeUtf8Text(v.body!));
        break;
      default:
        throw new Error("resolveJsonPassing converts every other type to jsonb");
    }
    bindings.push({ name: names[i]!, value: node });
  }
  return passingVars(bindings);
}

// evalFilter evaluates a predicate in a filter context — WHERE, ON, HAVING, a partial index's WHERE,
// ON CONFLICT … WHERE — and reports whether it keeps the row (it is TRUE). The top-level AND chain
// stops at the first conjunct that is not TRUE (FALSE or NULL: the predicate can no longer be TRUE),
// PostgreSQL's qual-list rule; each AND node charges on entry as in evalExpr, and every other node
// evaluates as a value (spec/design/cost.md §3).
export function* evalFilterSteps(e: RExpr, row: Row, env: EvalEnv, m: Meter): Steps<boolean> {
  const result = evalFilterMaybeSteps(e, row, env, m);
  return isPendingEval(result) ? yield* result : result;
}

export function evalFilterMaybeSteps(
  e: RExpr,
  row: Row,
  env: EvalEnv,
  m: Meter,
): EvalResult<boolean> {
  // Pushed filters and join keys commonly compare an integer slot with a
  // literal, binding or sibling slot. Both operands are already resolved,
  // have zero read cost and need no decimal or variable-length work.
  if (
    e.kind === "compare" &&
    e.lhs.kind === "column" &&
    e.collation === null &&
    kregOf(e) === undefined
  ) {
    const left = row[e.lhs.index];
    if (left?.kind === "int") {
      const r = e.rhs;
      const right =
        r.kind === "column" ? row[r.index] : r.kind === "param" ? env.params[r.index] : undefined;
      const y = r.kind === "constInt" ? r.value : right?.kind === "int" ? right.int : undefined;
      if (y !== undefined) {
        m.guard();
        m.charge(operatorCost(e.op));
        m.guard();
        const x = left.int;
        switch (e.op) {
          case "eq":
            return x === y;
          case "ne":
            return x !== y;
          case "lt":
            return x < y;
          case "le":
            return x <= y;
          case "gt":
            return x > y;
          case "ge":
            return x >= y;
          default:
            throw new Error("unexpected comparison");
        }
      }
    }
  }
  if (e.kind !== "and") {
    const value = evalExprMaybeSteps(e, row, env, m);
    return isPendingEval(value) ? resumeFilterValue(value) : isTrue(value);
  }
  m.guard();
  m.charge(operatorCost("and"));
  const left = evalFilterMaybeSteps(e.lhs, row, env, m);
  return isPendingEval(left)
    ? resumeFilterLeft(e.rhs, left, row, env, m)
    : left && evalFilterMaybeSteps(e.rhs, row, env, m);
}

function* resumeFilterValue(value: Steps<Value>): Steps<boolean> {
  return isTrue(yield* value);
}

function* resumeFilterLeft(
  rhs: RExpr,
  left: Steps<boolean>,
  row: Row,
  env: EvalEnv,
  m: Meter,
): Steps<boolean> {
  if (!(yield* left)) return false;
  const right = evalFilterMaybeSteps(rhs, row, env, m);
  return isPendingEval(right) ? yield* right : right;
}

// Of<K> is the RExpr variant evalExpr's case K narrows to; each large arm runs in a function of
// its own (see evalExpr).
type Of<K extends RExpr["kind"]> = Extract<RExpr, { kind: K }>;

// Most expression nodes finish without an effect. Keep that traversal as ordinary calls and
// construct a continuation only when a child actually needs one. Both drivers use this dispatch;
// pending continuations retain evaluated operands and never restart an expression.
export type EvalResult<T> = T | Steps<T>;

export function isPendingEval<T>(value: EvalResult<T>): value is Steps<T> {
  return typeof value === "object" && value !== null && "next" in value;
}

// evalUnmeteredSteps evaluates e as unmetered work on a scratch meter: an ordered-set or
// hypothetical-set direct argument at finalize, or a GIN / GiST query operand when its terms are
// extracted. An uncorrelated subquery in e that runs there on first use still charges its cost to
// the statement meter m (cost.md "Subqueries").
export function* evalUnmeteredSteps(e: RExpr, row: Row, env: EvalEnv, m: Meter): Steps<Value> {
  const scratch = env.exec.session.scratchMeter();
  try {
    return yield* evalExprSteps(e, row, env, scratch);
  } finally {
    m.chargeNested(scratch.nested);
  }
}

export function* evalExprSteps(e: RExpr, row: Row, env: EvalEnv, m: Meter): Steps<Value> {
  const value = evalExprMaybeSteps(e, row, env, m);
  return isPendingEval(value) ? yield* value : value;
}

type UnaryApply<E> = (e: E, value: Value, env: EvalEnv, m: Meter) => Value;
type BinaryApply<E> = (e: E, left: Value, right: Value, env: EvalEnv, m: Meter) => Value;
type CallApply<E> = (e: E, values: Value[], env: EvalEnv, m: Meter) => Value;

function evalUnaryOperand<E>(
  e: E,
  operand: RExpr,
  row: Row,
  env: EvalEnv,
  m: Meter,
  apply: UnaryApply<E>,
): EvalResult<Value> {
  const value = evalExprMaybeSteps(operand, row, env, m);
  return isPendingEval(value) ? resumeUnary(e, value, env, m, apply) : apply(e, value, env, m);
}

function* resumeUnary<E>(
  e: E,
  value: Steps<Value>,
  env: EvalEnv,
  m: Meter,
  apply: UnaryApply<E>,
): Steps<Value> {
  return apply(e, yield* value, env, m);
}

function evalBinaryOperands<E>(
  e: E,
  lhs: RExpr,
  rhs: RExpr,
  row: Row,
  env: EvalEnv,
  m: Meter,
  apply: BinaryApply<E>,
): EvalResult<Value> {
  const left = evalExprMaybeSteps(lhs, row, env, m);
  return isPendingEval(left)
    ? resumeBinaryLeft(e, left, rhs, row, env, m, apply)
    : evalBinaryRight(e, left, rhs, row, env, m, apply);
}

function* resumeBinaryLeft<E>(
  e: E,
  left: Steps<Value>,
  rhs: RExpr,
  row: Row,
  env: EvalEnv,
  m: Meter,
  apply: BinaryApply<E>,
): Steps<Value> {
  const result = evalBinaryRight(e, yield* left, rhs, row, env, m, apply);
  return isPendingEval(result) ? yield* result : result;
}

function evalBinaryRight<E>(
  e: E,
  left: Value,
  rhs: RExpr,
  row: Row,
  env: EvalEnv,
  m: Meter,
  apply: BinaryApply<E>,
): EvalResult<Value> {
  const right = evalExprMaybeSteps(rhs, row, env, m);
  return isPendingEval(right)
    ? resumeBinaryRight(e, left, right, env, m, apply)
    : apply(e, left, right, env, m);
}

function* resumeBinaryRight<E>(
  e: E,
  left: Value,
  right: Steps<Value>,
  env: EvalEnv,
  m: Meter,
  apply: BinaryApply<E>,
): Steps<Value> {
  return apply(e, left, yield* right, env, m);
}

function evalCallOperands<E>(
  e: E,
  args: readonly RExpr[],
  row: Row,
  env: EvalEnv,
  m: Meter,
  apply: CallApply<E>,
  strict = false,
): EvalResult<Value> {
  const values = collectOperands(args, row, env, m, strict);
  return isPendingEval(values)
    ? resumeCall(e, values, env, m, apply)
    : values === null
      ? nullValue()
      : apply(e, values, env, m);
}

function* resumeCall<E>(
  e: E,
  values: Steps<Value[] | null>,
  env: EvalEnv,
  m: Meter,
  apply: CallApply<E>,
): Steps<Value> {
  const resolved = yield* values;
  return resolved === null ? nullValue() : apply(e, resolved, env, m);
}

function collectOperands(
  args: readonly RExpr[],
  row: Row,
  env: EvalEnv,
  m: Meter,
  strict: boolean,
): EvalResult<Value[] | null> {
  const values: Value[] = [];
  const pending = appendOperands(args, row, env, m, values);
  return pending === undefined
    ? strictResult(values, strict)
    : resumeOperands(args, row, env, m, strict, values, pending);
}

// A strict call evaluates every operand, left to right, and only then yields NULL for a NULL one:
// a NULL argument never skips a later one's charges or errors (functions.md §3, cost.md §3).
function strictResult(values: Value[], strict: boolean): Value[] | null {
  return strict && values.some((v) => v.kind === "null") ? null : values;
}

// The filled prefix is also the next argument index. This one loop continues after every
// suspension, so a long argument list retains one continuation rather than a chain of them.
function appendOperands(
  args: readonly RExpr[],
  row: Row,
  env: EvalEnv,
  m: Meter,
  values: Value[],
): Steps<Value> | undefined {
  while (values.length < args.length) {
    const value = evalExprMaybeSteps(args[values.length]!, row, env, m);
    if (isPendingEval(value)) return value;
    values.push(value);
  }
}

function* resumeOperands(
  args: readonly RExpr[],
  row: Row,
  env: EvalEnv,
  m: Meter,
  strict: boolean,
  values: Value[],
  pending: Steps<Value>,
): Steps<Value[] | null> {
  for (;;) {
    values.push(yield* pending);
    const next = appendOperands(args, row, env, m, values);
    if (next === undefined) return strictResult(values, strict);
    pending = next;
  }
}

function applyNot(_e: Of<"not">, value: Value): Value {
  return boolNot(value);
}

function* resolveScratchSlot(row: Row, index: number, ref: Unfetched): Steps<Value> {
  const value = yield* resolveUnfetchedSelfSteps(ref);
  row[index] = value;
  return value;
}

export function evalExprMaybeSteps(e: RExpr, row: Row, env: EvalEnv, m: Meter): EvalResult<Value> {
  // Enforce the cost ceiling before evaluating this node (CLAUDE.md §13). evalExpr recurses once
  // per expression node, so guarding here bounds a pathological expression to ~O(1) overshoot; it
  // is a no-op when no ceiling is set (spec/design/cost.md §6).
  m.guard();
  switch (e.kind) {
    case "column": {
      // A deferred large value the static touched set missed resolves ON TOUCH — the B4
      // demand-fault backstop (spec/design/bplus-reshape.md §5): deterministic rows, never a
      // NULL-fold; deliberately unmetered (§6).
      const v = row[e.index]!;
      if (v.kind !== "unfetched") return v;
      return row.resolveInPlace
        ? resolveScratchSlot(row, e.index, v.ref)
        : resolveUnfetchedSelfSteps(v.ref);
    }
    case "outerColumn": {
      // A correlated reference: column `index` of the enclosing row `level` hops out (§26), with
      // the same demand-fault backstop as the column case.
      const v = env.outer[env.outer.length - e.level]![e.index]!;
      return v.kind === "unfetched" ? resolveUnfetchedSelfSteps(v.ref) : v;
    }
    case "param":
      // The supplied value, already coerced to its inferred type by bindParams before execution
      // (spec/design/api.md §5).
      return env.params[e.index]!;
    case "constInt":
      return intValue(e.value);
    case "constFloat":
      // The value was already width-rounded at resolve (f32 frounded); rebuild the Value.
      return e.ty === "f32" ? float32Value(e.value) : float64Value(e.value);
    case "constBool":
      return { kind: "bool", value: e.value };
    case "constText":
      return textValue(e.value);
    case "constBpchar":
      return { kind: "bpchar", text: e.value };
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
    case "constNull":
      return nullValue();
    case "constEnum":
      return { kind: "enum", e: e.value };
    case "constHost":
      return e.value;
    case "enumFunc":
      return evalEnumFuncNode(e, row, env, m);
    case "row":
      return evalRowNode(e, row, env, m);
    case "array":
      return evalArrayNode(e, row, env, m);
    case "constArray":
      // A folded array constant (shape preserved) — return it directly.
      return e.value;
    case "constRange":
      // A folded range constant (already canonical) — return it directly.
      return e.value;
    case "field":
      return evalFieldNode(e, row, env, m);
    case "subscript":
      return evalSubscriptNodeSteps(e, row, env, m);
    case "cast":
      return evalCastNode(e, row, env, m);
    case "arrayCast":
      return evalArrayCastNode(e, row, env, m);
    case "rowFloat":
      // A composite compared with floats: its integer and decimal fields beside a float take the
      // implicit cast to f64 (float.md §6) — 22003 as the cast node, charged nothing.
      return applyFloatConv(e.conv, evalExpr(e.operand, row, env, m));
    case "compositeCast":
      return evalCompositeCastNode(e, row, env, m);
    // A cast to a domain (spec/design/domain.md §4): the base conversion, then the domain's check
    // plan. A domain cast is one operator_eval; the plan charges only its checks.
    case "domainCoerce":
      return evalUnaryOperand(e, e.operand, row, env, m, applyDomainCoerce);
    // A virtual generated column's assignment coercion (generated-columns.md §5.2): one
    // operator_eval, then the stored-value conversion.
    case "assignCoerce":
      m.charge(COSTS.operatorEval);
      return evalUnaryOperand(e, e.operand, row, env, m, applyAssignCoerce);
    // A host type's typmod coercion (host-types.md §2.5): one operator_eval per typmod_apply call.
    case "hostTypmod":
      return evalUnaryOperand(e, e.operand, row, env, m, applyHostTypmod);
    case "neg":
      return evalNegNode(e, row, env, m);
    case "not": {
      m.charge(operatorCost("not"));
      return evalUnaryOperand(e, e.operand, row, env, m, applyNot);
    }
    case "arith":
      return evalArithNode(e, row, env, m);
    case "compare":
      return evalCompareNode(e, row, env, m);
    // AND / OR short-circuit left to right (cost.md §3): a FALSE left operand decides AND, a TRUE
    // one decides OR, and the right operand is then never evaluated or charged.
    case "and":
      return evalBooleanNode(e, row, env, m);
    case "or":
      return evalBooleanNode(e, row, env, m);
    case "inList":
      return evalInList(e, row, env, m);
    case "jsonGet":
      return evalJsonGetNodeSteps(e, row, env, m);
    case "jsonContains":
      return evalJsonContainsNodeSteps(e, row, env, m);
    case "jsonHasKey":
      return evalJsonHasKeyNodeSteps(e, row, env, m);
    case "jsonConcat":
      return evalJsonConcatNodeSteps(e, row, env, m);
    case "jsonDelete":
      return evalJsonDeleteNodeSteps(e, row, env, m);
    case "isNull":
      return evalIsNullNode(e, row, env, m);
    case "isJson":
      return evalIsJsonNode(e, row, env, m);
    case "isBool":
      return evalIsBoolNode(e, row, env, m);
    case "jsonCtor":
      return evalJsonCtorNode(e, row, env, m);
    case "distinct":
      return evalDistinctNode(e, row, env, m);
    case "like":
      return evalLikeNodeSteps(e, row, env, m);
    case "regex":
      return evalRegexNodeSteps(e, row, env, m);
    case "regexFunc":
      return evalRegexFuncNodeSteps(e, row, env, m);
    case "casing":
      return evalCasingNode(e, row, env, m);
    case "atTimeZone":
      return evalAtTimeZoneNodeSteps(e, row, env, m);
    case "dateTrunc":
      return evalDateTruncNodeSteps(e, row, env, m);
    case "extract":
      return evalExtractNodeSteps(e, row, env, m);
    case "dateConvert":
      return evalDateConvertNode(e, row, env, m);
    case "dateClock":
      return evalDateClockNode(e, env, m);
    case "case":
      return evalCaseNodeSteps(e, row, env, m);
    case "coalesce":
      return evalCoalesceNodeSteps(e, row, env, m);
    case "greatestLeast":
      return evalGreatestLeastNodeSteps(e, row, env, m);
    case "nullIf":
      return evalNullIfNode(e, row, env, m);
    case "hostFunc":
      return evalHostFuncNode(e, row, env, m);
    case "scalarFunc":
      return evalScalarFuncNode(e, row, env, m);
    case "arrayFunc":
      return evalArrayFuncNode(e, row, env, m);
    case "rangeFunc":
      return evalRangeFuncNode(e, row, env, m);
    case "rangeCtor":
      return evalRangeCtorNodeSteps(e, row, env, m);
    case "rangeOp":
      return evalRangeOpNodeSteps(e, row, env, m);
    case "rangeSetOp":
      return evalRangeSetOpNodeSteps(e, row, env, m);
    case "variadic":
      return evalVariadicNodeSteps(e, row, env, m);
    case "jsonBuild":
      return evalJsonBuildNodeSteps(e, row, env, m);
    case "jsonSetInsert":
      return evalJsonSetInsertNodeSteps(e, row, env, m);
    case "jsonImage":
      return evalJsonImageNodeSteps(e, row, env, m);
    case "jsonObjectFromArrays":
      return evalJsonObjectFromArraysNodeSteps(e, row, env, m);
    case "jsonPathFn":
      return evalJsonPathFnNodeSteps(e, row, env, m);
    case "jsonSqlFn":
      return evalJsonSqlFnNodeSteps(e, row, env, m);
    case "subquery":
      return evalSubqueryNodeSteps(e, row, env, m);
    case "inValues":
      return evalInValuesNodeSteps(e, row, env, m);
    case "initPlan":
      return evalInitPlanNode(e, row, env, m);
    case "quantified":
      return evalQuantifiedNodeSteps(e, row, env, m);
    case "widthBucketArray":
      return evalWidthBucketArrayNodeSteps(e, row, env, m);
  }
}

function evalRowNode(e: Of<"row">, row: Row, env: EvalEnv, m: Meter): EvalResult<Value> {
  // A ROW(...) constructor — one operator_eval, then build the composite from the evaluated
  // fields (spec/design/composite.md §1, cost.md §9).
  m.charge(COSTS.operatorEval);
  return evalCallOperands(e, e.fields, row, env, m, applyRow);
}

function applyRow(_e: Of<"row">, vals: Value[], _env: EvalEnv, _m: Meter): Value {
  return compositeValue(vals);
}

function evalArrayNode(e: Of<"array">, row: Row, env: EvalEnv, m: Meter): EvalResult<Value> {
  // An ARRAY[...] constructor — one operator_eval. A `nested` constructor stacks its sub-arrays
  // into one higher dimension (spec/design/array.md §4); otherwise a flat 1-D array.
  m.charge(COSTS.operatorEval);
  checkArraySize(e.elements.length);
  return evalCallOperands(e, e.elements, row, env, m, applyArray);
}

function applyArray(e: Of<"array">, vals: Value[], _env: EvalEnv, m: Meter): Value {
  // A decimal[] constructor widens its integer elements (scale 0), as COALESCE does.
  const elems = e.coerceDecimal ? vals.map((v) => coerceCaseValue(v, true)) : vals;
  if (e.elemSig !== undefined) {
    // A host call's spread variadic arguments convert to their element type as arguments do
    // (extensibility.md §4.2.7), charging nothing.
    for (let i = 0; i < elems.length; i++) elems[i] = coerceSigArg(e.elemSig, elems[i]!);
  }
  const out = e.nested ? buildNestedArray(elems) : arrayValue(elems);
  // A growth kernel (cost.md §8.1), free when every element is constant.
  if (!e.elements.every(rexprIsConstant)) chargeOutput(m, out);
  return out;
}

function evalFieldNode(e: Of<"field">, row: Row, env: EvalEnv, m: Meter): EvalResult<Value> {
  // Field selection — one operator_eval, then pull the resolved field ordinal out of the
  // evaluated composite. A whole-value-NULL composite yields NULL (PG); the index is in range
  // by construction (resolve fixed it against the static field list).
  m.charge(COSTS.operatorEval);
  return evalUnaryOperand(e, e.base, row, env, m, applyField);
}

function applyField(e: Of<"field">, base: Value, _env: EvalEnv, _m: Meter): Value {
  if (base.kind === "null") return nullValue();
  if (base.kind !== "composite") throw typeError("internal: field access on a non-composite value");
  return base.fields[e.index]!;
}

function* evalSubscriptNodeSteps(
  e: Of<"subscript">,
  row: Row,
  env: EvalEnv,
  m: Meter,
): Steps<Value> {
  // Array subscript `base[..][..]` — one operator_eval (spec/design/array.md §6). A NULL array
  // or any NULL subscript bound yields NULL; element access returns the element (or NULL), slice
  // access a (renumbered) sub-array. The per-element walk is internal (unmetered).
  m.charge(COSTS.operatorEval);
  return yield* evalSubscriptSteps(e, row, env, m);
}

function evalCastNode(e: Of<"cast">, row: Row, env: EvalEnv, m: Meter): EvalResult<Value> {
  m.charge(COSTS.operatorEval);
  return evalUnaryOperand(e, e.operand, row, env, m, applyCast);
}

function applyCast(e: Of<"cast">, v0: Value, env: EvalEnv, m: Meter): Value {
  if (v0.kind === "null") return nullValue();
  if (e.kreg !== undefined) return kernelIntConvert(e, v0);
  // A bpchar source (spec/design/bpchar.md §6): to text / varchar it strips its trailing spaces; to
  // bpchar it keeps its value (the length coercion below); to any other type it is read as its
  // PADDED string, PostgreSQL's I/O cast.
  let v: Value = v0;
  if (v0.kind === "bpchar") {
    if (isText(e.target)) v = textValue(bpcharTrim(v0.text));
    else if (!isBpchar(e.target)) v = textValue(v0.text);
  }
  // Any scalar → bpchar (bpchar.md §6): its text form, then the char(n) length pads or cuts it.
  if (isBpchar(e.target)) {
    let out: Value;
    if (v.kind === "bpchar") out = v;
    else if (v.kind === "text") out = bpcharValue(v.text);
    else {
      out = bpcharValue(scalarToText(v, env, m));
      if ((isByteaValue(v) || v.kind === "jsonb") && !rexprIsConstant(e.operand))
        chargeOutput(m, out);
    }
    if (e.varcharLen !== null && out.kind === "bpchar")
      return bpcharValue(bpcharCastToLen(out.text, e.varcharLen));
    return out;
  }
  // Any scalar → text (casts.toml, types.md §5): the type's own output form, timestamptz in the
  // session zone.
  // A cast into a preloaded type with no scalar member: its target is the entry
  // (builtin-registration.md §3.6 item 5). An inline one's (json's, jsonb's) is an I/O cast,
  // rendering jsonb into json a growth kernel (cost.md §8.1); uuid ⇄ bytea moves the raw bytes.
  if (e.to !== undefined) {
    if (!e.to.inline) return castBetweenByteClasses(v, e.to);
    let out = castIntoEntry(v, e.to, env, m);
    if (e.temporal !== null) {
      // A target written with its typmod (time(p)): the entry's typmod rule.
      out = e.to.applyInlineTypmod(out, { decimal: null, varcharLen: null, temporal: e.temporal });
    }
    if (v.kind === "jsonb" && out.kind === "json" && !rexprIsConstant(e.operand)) {
      chargeOutput(m, out);
    }
    return out;
  }
  const out = isText(e.target)
    ? textValue(scalarToText(v, env, m))
    : e.temporal !== null
      ? evalTemporalCast(v, e.target, e.temporal)
      : evalCast(v, e.target, e.typmod);
  // Rendering bytea (hex) or jsonb (escapes) to text, and jsonb to json, is a growth kernel
  // (cost.md §8.1). The full render is charged, before any varchar(n) truncation below.
  if (
    (v.kind === "jsonb" || isByteaValue(v)) &&
    (out.kind === "text" || out.kind === "json") &&
    !rexprIsConstant(e.operand)
  )
    chargeOutput(m, out);
  // A varchar(n) cast target silently truncates the resulting text to n code points (the
  // explicit-cast rule, spec/design/types.md §15) — applied after any *→text conversion.
  if (e.varcharLen !== null && out.kind === "text") {
    return textValue(truncateToChars(out.text, e.varcharLen));
  }
  return out;
}

// evalTemporalCast is a cast to a qualified interval target: a value already of the type is cut (the
// typmod scaling Cast — interval.md §6.1). A runtime text is read WITHOUT the qualifier and then cut to it, as PostgreSQL's
// CoerceViaIO + interval_scale does — only a literal or an assigned/record string is read under the
// qualifier.
function evalTemporalCast(v: Value, target: ScalarType, tm: TemporalTypmod): Value {
  if (v.kind === "interval" && target === "intervalcarrier") {
    return intervalValue(adjustIntervalTypmod(v.iv, tm));
  }
  const out = evalCast(v, target, null);
  if (out.kind === "interval") return intervalValue(adjustIntervalTypmod(out.iv, tm));
  return out;
}

function evalArrayCastNode(
  e: Of<"arrayCast">,
  row: Row,
  env: EvalEnv,
  m: Meter,
): EvalResult<Value> {
  // The three array-involving casts (spec/design/array.md §7): array → text (array_out),
  // runtime text → T[] (array_in per row), and element-wise array → array (each element through
  // the scalar cast). The node carries the cast's operator_eval charge (no new cost unit),
  // except an array converted to a common type, which charges only its elements' calls.
  if (e.unifyCast !== true) m.charge(COSTS.operatorEval);
  return evalUnaryOperand(e, e.operand, row, env, m, applyArrayCast);
}

function applyArrayCast(e: Of<"arrayCast">, v: Value, env: EvalEnv, m: Meter): Value {
  // A typmod'd target (`…::numeric(5,2)[]`) coerces each converted element under the explicit-cast
  // rule (spec/design/array.md §13).
  const converted = convertArrayCast(e, v, env, m);
  return e.typmod === null ? converted : castArrayTypmod(converted, e.typmod);
}

// arrayHasScalarElems reports whether every present element of `a` already holds the scalar target
// element type of an array cast — the identity cast to a typmod'd target (decimal[] →
// decimal(5,2)[], array.md §13), whose elements need only the typmod. Only the typmod-bearing
// element types qualify.
function arrayHasScalarElems(a: Value[], toElem: ColType | null): boolean {
  if (toElem === null || toElem.kind !== "scalar") return false;
  const s = toElem.scalar;
  return a.every((el) => {
    switch (el.kind) {
      case "null":
        return true;
      case "decimal":
        return isDecimal(s);
      case "text":
        return isText(s);
      case "bpchar":
        return isBpchar(s);
      case "timestamp":
        return toElem.host?.valueKind === "timestamp";
      case "timestamptz":
        return toElem.host?.valueKind === "timestamptz";
      case "time":
        return toElem.host?.valueKind === "time";
      case "interval":
        return toElem.host?.valueKind === "interval";
      default:
        return false;
    }
  });
}

function convertArrayCast(e: Of<"arrayCast">, v: Value, env: EvalEnv, m: Meter): Value {
  if (v.kind === "null") return nullValue();
  if (e.toElem === null) {
    // array → text: render via array_out (PG-byte-exact §7). A timestamptz at any depth renders
    // in the SESSION zone, one timezone unit per finite instant, charged before rendering like
    // the scalar text cast (timezones.md §9.5). A growth kernel: element quoting can expand
    // strings (cost.md §8.1).
    const a = v as { dims: number[]; lbounds: number[]; elements: Value[] };
    const zoned = a.elements.reduce((n, el) => n + zoneRenderCount(el), 0);
    if (zoned > 0) {
      m.charge(COSTS.timezone * BigInt(zoned));
      m.guard();
    }
    const out = textValue(arrayOutZoned(a, env.exec.session.timeZone));
    return growthResult(m, [e.operand], out);
  }
  if (v.kind === "text") {
    // runtime text → T[]: coerce the per-row string via array_in against the target element
    // ColType (22P02 malformed / 2202E inverted bound — the same as the '{…}'::T[] literal).
    return coerceStringToArray(v.text, e.toElem, env.exec.inputZone());
  }
  if (v.kind !== "array") throw new Error("an arrayCast operand is text or array (resolver-gated)");
  // the identity cast to a typmod'd target: the elements already have the target element type, so
  // only the typmod applies (in applyArrayCast).
  if (e.typmod !== null && arrayHasScalarElems(v.elements, e.toElem)) return v;
  if (e.hostElem !== undefined) {
    return evalHostArrayCast(e, v, env.exec, m);
  }
  // element-wise text[] → enum[]: each present element through enum_in (spec/design/enum.md §2).
  if (e.toElem.kind === "enum") {
    const t = e.toElem.t;
    const elements = v.elements.map(
      (el): Value => (el.kind === "text" ? { kind: "enum", e: t.parse(el.text) } : el),
    );
    return { kind: "array", dims: v.dims, lbounds: v.lbounds, elements };
  }
  // element-wise array → other-element-array: every non-null element through the scalar element
  // cast (unconstrained here — a target element typmod applies after, in applyArrayCast); the shape
  // (dims/lbounds) is preserved and a NULL element stays NULL. The target element is always a
  // scalar (a same-element array is the identity: no node, or the typmod-only arm above).
  if (e.toElem.kind !== "scalar") {
    throw new Error("an array→array element cast has a scalar target element");
  }
  const scalar = e.toElem.scalar;
  const toHost = e.toElem.host ?? null;
  const elements = v.elements.map((el0) => {
    if (el0.kind === "null") return nullValue();
    // A bpchar element (bpchar.md §6): to text strips, to bpchar keeps, to any other type reads its
    // padded string.
    let el: Value = el0;
    if (el0.kind === "bpchar") {
      if (isText(scalar)) el = textValue(bpcharTrim(el0.text));
      else if (!isBpchar(scalar)) el = textValue(el0.text);
    }
    if (isText(scalar)) return textValue(scalarToText(el, env, m));
    if (isBpchar(scalar)) return bpcharValue(scalarToText(el, env, m));
    // A scalarless built-in element target (bytea[] ⇄ uuid[]): its entry is the target
    // (builtin-registration.md §3.6 item 5).
    if (toHost !== null) return castBetweenByteClasses(el, toHost);
    return evalCast(el, scalar, null);
  });
  const out: Value = { kind: "array", dims: v.dims, lbounds: v.lbounds, elements };
  // bytea → text renders hex, so a bytea[] → text[] cast is a growth kernel (cost.md §8.1),
  // charged for the whole result array.
  if (isText(scalar) && v.elements.some(isByteaValue)) {
    return growthResult(m, [e.operand], out);
  }
  return out;
}

function applyAssignCoerce(e: Of<"assignCoerce">, v: Value, env: EvalEnv, m: Meter): Value {
  if (v.kind === "null") return v;
  return coerceForStore(
    v,
    e.colType,
    e.typmod.decimal,
    e.typmod.varcharLen,
    e.typmod.temporal,
    e.typmod.host,
    false,
    e.column,
    env.exec.meteredInputZone(m),
  );
}

function applyHostTypmod(e: Of<"hostTypmod">, v: Value, env: EvalEnv, m: Meter): Value {
  if (v.kind === "text" || v.kind === "bpchar") {
    // A cast of runtime text to a type with a typmod input (host-types.md §2.5): the text read under
    // the typmod, charged as the I/O cast and the typmod call it replaces.
    const iz = e.entry.typmodReadsSession ? env.exec.meteredInputZone(m) : undefined;
    return evalHostTypmodInput(e, v.text, iz, m);
  }
  return evalHostTypmod(e, v, m);
}

function applyDomainCoerce(e: Of<"domainCoerce">, v: Value, env: EvalEnv, m: Meter): Value {
  if (e.label !== null) m.charge(COSTS.operatorEval);
  if (e.assign !== undefined && v.kind !== "null") {
    // A function argument coerced to a domain parameter (coerceDomainArgs): first to the domain's
    // base, with its typmod.
    const tm = e.assign.typmod;
    v = coerceForStore(
      v,
      e.assign.colType,
      tm.decimal,
      tm.varcharLen,
      tm.temporal,
      tm.host,
      false,
      "",
      env.exec.meteredInputZone(m),
    );
  }
  env.exec.applyDomainPlan(e.plan, v, env, m);
  return v;
}

function evalCompositeCastNode(
  e: Of<"compositeCast">,
  row: Row,
  env: EvalEnv,
  m: Meter,
): EvalResult<Value> {
  // The two runtime composite casts (spec/design/composite.md §8): composite → text renders
  // record_out, and runtime text → composite parses record_in against the target composite's field
  // types (22P02 malformed / a field's own input error — the same errors the '(…)'::addr literal
  // path raises). One operator_eval, like arrayCast.
  m.charge(COSTS.operatorEval);
  return evalUnaryOperand(e, e.operand, row, env, m, applyCompositeCast);
}

function applyCompositeCast(e: Of<"compositeCast">, v: Value, env: EvalEnv, m: Meter): Value {
  if (v.kind === "null") return nullValue();
  if (v.kind === "composite" && e.to === null) {
    // A timestamptz at any depth renders in the SESSION zone, one timezone unit per finite
    // instant, charged before rendering (timezones.md §9.5). A growth kernel: field quoting can
    // expand strings (cost.md §8.1).
    const zoned = v.fields.reduce((n, f) => n + zoneRenderCount(f), 0);
    if (zoned > 0) {
      m.charge(COSTS.timezone * BigInt(zoned));
      m.guard();
    }
    const out = textValue(recordOutZoned(v.fields, env.exec.session.timeZone));
    return growthResult(m, [e.operand], out);
  }
  if (v.kind === "text" && e.to !== null && e.to.kind === "composite") {
    return coerceRecordTextToValue(v.text, e.to, env.exec.inputZone());
  }
  // The enum casts (spec/design/enum.md §2): enum → text renders the label; runtime text → enum
  // parses it (enum_in, 22P02 for no such label).
  if (v.kind === "enum" && e.to === null) return textValue(v.e.label);
  // The host I/O casts (host-types.md §5.1): host → text runs the output; text → host the input.
  if (v.kind === "host" && e.to === null) return textValue(hostOutput(v));
  if (e.to !== null && e.to.kind === "scalar" && e.to.host !== undefined) {
    if (v.kind === "text" || v.kind === "bpchar") {
      // A STABLE input reads the session (host-types.md §5.1).
      const h = e.to.host;
      if (!h.isPreloaded && h.readsSession()) {
        return parseTypeInputIn(h, v.text, env.exec.meteredInputZone(m));
      }
      return parseTypeInput(h, v.text);
    }
  }
  if (v.kind === "text" && e.to !== null && e.to.kind === "enum") {
    return { kind: "enum", e: e.to.t.parse(v.text) };
  }
  throw new Error("a compositeCast operand is text or composite (resolver-gated)");
}

function evalEnumFuncNode(e: Of<"enumFunc">, row: Row, env: EvalEnv, m: Meter): EvalResult<Value> {
  // The enum support functions (spec/design/enum.md §6): one operator_eval, over the label table
  // captured at resolve. Arguments are evaluated (left to right) for their bounds only; the first
  // argument's value is otherwise ignored. Non-strict.
  m.charge(COSTS.operatorEval);
  return evalCallOperands(e, e.args, row, env, m, applyEnumFunc);
}

function applyEnumFunc(e: Of<"enumFunc">, vals: Value[], _env: EvalEnv, _m: Meter): Value {
  return evalEnumFunc(e.func, e.ty, vals);
}

function evalNegNode(e: Of<"neg">, row: Row, env: EvalEnv, m: Meter): EvalResult<Value> {
  m.charge(operatorCost("neg"));
  return evalUnaryOperand(e, e.operand, row, env, m, applyNeg);
}

function applyNeg(e: Of<"neg">, v: Value, _env: EvalEnv, _m: Meter): Value {
  if (v.kind === "null") return nullValue();
  if (isInterval(e.result)) {
    if (v.kind !== "interval") throw typeError("internal: non-interval unary minus");
    return intervalValue(intervalNeg(v.iv));
  }
  if (isDecimal(e.result)) {
    return decimalValue(
      (v.kind === "int" ? Decimal.fromBigInt(v.int) : (v as { dec: Decimal }).dec).negate(),
    );
  }
  if (isFloat(e.result)) {
    // Negation flips the sign (no overflow); -NaN is NaN, -Inf is -Inf per IEEE. f32 stays
    // binary32 (negation never changes the width's representability, but fround keeps the path
    // uniform). float.md §5.
    if (v.kind !== "f32" && v.kind !== "f64") throw typeError("internal: non-float unary minus");
    return e.result === "f32" ? float32Value(-v.value) : float64Value(-v.value);
  }
  // A host operand is an integer engine kernel's over a host type of its class (engine_kernel.ts).
  if (v.kind !== "int" && v.kind !== "host") throw typeError("internal: boolean unary minus");
  const n = -v.int!;
  const hostResult = e.kreg?.hostResult ?? null;
  if (hostResult !== null) {
    // An integer engine kernel over a host result type: its own out-of-range error.
    if (!inRange(e.result, n)) throw hostResult.outOfRange();
    return kernelHostInt(e.kreg!, n);
  }
  if (!inRange(e.result, n)) throw overflow(e.result);
  return intValue(n);
}

function evalArithNode(e: Of<"arith">, row: Row, env: EvalEnv, m: Meter): EvalResult<Value> {
  m.charge(operatorCost(e.op));
  return evalBinaryOperands(e, e.lhs, e.rhs, row, env, m, applyArith);
}

function applyArith(e: Of<"arith">, a: Value, b: Value, _env: EvalEnv, m: Meter): Value {
  if (a.kind === "null" || b.kind === "null") return nullValue();
  // Date arithmetic (spec/design/date.md §6): date ± int → date, date − date → i32, date ±
  // interval → timestamp. A Date operand is present iff this is date arithmetic (the resolver
  // settled e.result accordingly), so intercept it before the interval/timestamp/integer
  // dispatch below (which assume non-date operands).
  // Time arithmetic (spec/design/time.md §6) — checked first: `date + time` has a Date operand but
  // is time arithmetic.
  if (a.kind === "time" || b.kind === "time") return evalTimeArith(e.op, a, b);
  if (a.kind === "date" || b.kind === "date") return evalDateArith(e.op, a, b, e.result);
  if (isInterval(e.result) && (e.op === "mul" || e.op === "div")) {
    // interval * f64, f64 * interval, interval / f64 → interval (PostgreSQL's interval_mul /
    // interval_div; spec/design/interval.md §5). The resolver cast the factor to f64. A zero
    // divisor traps 22012.
    const ivVal = a.kind === "interval" ? a : (b as { iv: Interval });
    const numVal = a.kind === "interval" ? b : a;
    if (numVal.kind !== "f64" && numVal.kind !== "f32") {
      throw typeError("internal: non-float interval-scale factor");
    }
    return intervalValue(intervalScale(ivVal.iv, numVal.value, e.op === "div"));
  }
  if (isInterval(e.result)) {
    // interval ± interval → interval; timestamp[tz] − timestamp[tz] → interval (§5).
    if (a.kind === "interval" && b.kind === "interval") {
      return intervalValue(e.op === "add" ? intervalAdd(a.iv, b.iv) : intervalSub(a.iv, b.iv));
    }
    if (
      (a.kind === "timestamp" && b.kind === "timestamp") ||
      (a.kind === "timestamptz" && b.kind === "timestamptz")
    ) {
      return intervalValue(tsDiff(a.micros, b.micros));
    }
    throw typeError("internal: bad temporal-difference operands");
  }
  if (
    a.kind === "timestamp" ||
    b.kind === "timestamp" ||
    a.kind === "timestamptz" ||
    b.kind === "timestamptz"
  ) {
    // timestamp[tz] ± interval → timestamp[tz] (calendar month-add; interval + ts commutes;
    // timestamp − timestamp is the interval result above). Found by the operands' kinds: timestamp
    // has no scalar member (builtin-registration.md §3.6 item 5).
    let instant: bigint;
    let iv: Interval;
    if (a.kind === "interval") {
      iv = a.iv;
      instant = (b as { micros: bigint }).micros;
    } else {
      instant = (a as { micros: bigint }).micros;
      iv = (b as { iv: Interval }).iv;
    }
    if (a.kind === "timestamptz" || b.kind === "timestamptz") {
      // A timestamptz shifts in the SESSION zone (PG timestamptz_pl_interval; interval.md §5): its
      // months/days steps each consult the zone, charged one timezone unit apiece before the shift
      // runs (cost.md, the AT TIME ZONE unit).
      const n = tsShiftZoneConsults(instant, iv);
      if (n !== 0n) {
        m.charge(n * COSTS.timezone);
        m.guard();
      }
      return timestamptzValue(
        tsShiftZoned(instant, iv, e.op === "sub", _env.exec.session.timeZone),
      );
    }
    return timestampValue(tsShift(instant, iv, e.op === "sub"));
  }
  if (isDecimal(e.result)) {
    // Decimal arithmetic: widen any integer operand to decimal, then apply the op with
    // PG's scale rules (spec/design/decimal.md §4). The size-scaled decimal_work is
    // charged BEFORE the operation runs, so a cost ceiling aborts ahead of the limb
    // work (spec/design/cost.md §3 "decimal_work").
    const da = toDecimal(a);
    const db = toDecimal(b);
    m.charge(decimalWorkCost(decimalArithWork(e.op, da, db) - 1));
    m.guard();
    return decimalValue(evalDecimalArith(e.op, da, db));
  }
  if (isFloat(e.result)) {
    // Float arithmetic: the resolver promoted both operands to e.result's width (mixed-width
    // pairs were cast to f64), so both are the same float kind here. One IEEE op per node
    // (no FMA fusion — structural in the tree walker, float.md §5).
    if ((a.kind !== "f32" && a.kind !== "f64") || (b.kind !== "f32" && b.kind !== "f64")) {
      throw typeError("internal: non-float arithmetic");
    }
    return evalFloatArith(e.op, a.value, b.value, e.result);
  }
  if (e.kreg !== undefined) return kernelArith(e, a, b);
  if (a.kind !== "int" || b.kind !== "int") throw typeError("internal: non-integer arithmetic");
  return evalArith(e.op, a.int, b.int, e.result);
}

// kernelIntConvert is an integer conversion kernel's evaluation (int16_to_int32 …, a cast node bound
// from a registration): the source's lane value, checked against the target class's range (22003,
// the host result type's own error over one), bound to the declared result.
function kernelIntConvert(e: Of<"cast">, v: Value): Value {
  const k = e.kreg!;
  const n = (v as { int: bigint }).int;
  if (!inRange(e.target, n)) {
    throw k.hostResult !== null ? k.hostResult.outOfRange() : overflow(e.target);
  }
  return k.hostResult !== null ? kernelHostInt(k, n) : intValue(n);
}

// kernelArith is an integer engine kernel's arithmetic (engine_kernel.ts): the operands' integers
// (an i64's, or a host value's of the kernel's class), the result bound to the host result type when
// there is one — whose own out-of-range error replaces the class carrier's.
function kernelArith(e: Of<"arith">, a: Value, b: Value): Value {
  const k = e.kreg!;
  const x = (a as { int: bigint }).int;
  const y = (b as { int: bigint }).int;
  if (k.hostResult === null) return evalArith(e.op, x, y, e.result);
  let v: Value;
  try {
    v = evalArith(e.op, x, y, e.result);
  } catch (err) {
    throw kernelRangeError(k, err);
  }
  return kernelHostInt(k, (v as { int: bigint }).int);
}

function evalCompareNode(e: Of<"compare">, row: Row, env: EvalEnv, m: Meter): EvalResult<Value> {
  m.charge(operatorCost(e.op));
  return evalBinaryOperands(e, e.lhs, e.rhs, row, env, m, applyCompare);
}

function applyCompare(e: Of<"compare">, a: Value, b: Value, _env: EvalEnv, m: Meter): Value {
  // A decimal(-promotable) pair charges size-scaled decimal_work — once per node, even
  // where <=/>= decompose internally (spec/design/cost.md §3 "decimal_work").
  m.charge(decimalWorkCost(decimalCmpWork(a, b) - 1));
  m.guard();
  // A collated ORDERING comparison (< <= > >=) over two non-NULL text values orders by the
  // collation's UCA sort key (spec/design/collation.md §7), charging the collate unit per code
  // point of each operand (cost.md "collate"). =/<> are byte-equality even under a deterministic
  // collation (§7), so they take the plain path and charge no collate. A NULL operand ⇒ Unknown
  // (no sort key). codePointCount counts code points (NOT s.length — the UTF-16 trap, §8).
  if (e.collation !== null && (e.op === "lt" || e.op === "gt" || e.op === "le" || e.op === "ge")) {
    // A bpchar operand compares its stripped value (bpchar.md §4).
    const pair = stringPair(a, b);
    if (pair !== null) {
      const [x, y] = pair;
      m.charge(COSTS.collate * BigInt(codePointCount(x) + codePointCount(y)));
      m.guard();
      const c = collatedCmp(e.collation, x, y);
      let res: boolean;
      switch (e.op) {
        case "lt":
          res = c < 0;
          break;
        case "gt":
          res = c > 0;
          break;
        case "le":
          res = c <= 0;
          break;
        default: // "ge"
          res = c >= 0;
      }
      return { kind: "bool", value: res };
    }
    // Two text[] values walk their element pairs under the collation, charging collate per
    // compared pair (collation.md §11).
    if (a.kind === "array" && b.kind === "array") {
      const c = collatedArrayCmp(e.collation, a, b, m);
      let res: boolean;
      switch (e.op) {
        case "lt":
          res = c < 0;
          break;
        case "gt":
          res = c > 0;
          break;
        case "le":
          res = c <= 0;
          break;
        default: // "ge"
          res = c >= 0;
      }
      return { kind: "bool", value: res };
    }
    // Either operand NULL ⇒ Unknown (text comparison is three-valued).
    return { kind: "null" };
  }
  // Variable-length text/bytea comparison scans up to the shorter operand's length (code points
  // / bytes); charge varlen_compare × (W − 1) so the per-comparison length work an untrusted
  // join / correlated re-scan can amplify by fan-out is metered, not flat (spec/design/cost.md
  // §3 "varlen_compare"). Collated ORDERING already charged collate above and returned; this
  // covers =/<>, C/default-collation ordering, and all bytea.
  m.charge(varlenCompareCost(varlenCompareWork(a, b) - 1));
  m.guard();
  switch (e.op) {
    case "eq":
      return from3(eq3(a, b));
    case "ne":
      return from3(not3(eq3(a, b)));
    case "lt":
      return from3(lt3(a, b));
    case "gt":
      return from3(gt3(a, b));
    case "le":
      return from3(or3(lt3(a, b), eq3(a, b)));
    default: // "ge"
      return from3(or3(gt3(a, b), eq3(a, b)));
  }
}

function evalBooleanNode(e: Of<"and" | "or">, row: Row, env: EvalEnv, m: Meter): EvalResult<Value> {
  if (e.kind === "or" && e.lhs.kind === "or") return evalOrChain(e, row, env, m);
  m.charge(operatorCost(e.kind));
  const left = evalExprMaybeSteps(e.lhs, row, env, m);
  return isPendingEval(left)
    ? resumeBooleanLeft(e, left, row, env, m)
    : evalBooleanRight(e, left, row, env, m);
}

function* resumeBooleanLeft(
  e: Of<"and" | "or">,
  left: Steps<Value>,
  row: Row,
  env: EvalEnv,
  m: Meter,
): Steps<Value> {
  const result = evalBooleanRight(e, yield* left, row, env, m);
  return isPendingEval(result) ? yield* result : result;
}

function evalBooleanRight(
  e: Of<"and" | "or">,
  left: Value,
  row: Row,
  env: EvalEnv,
  m: Meter,
): EvalResult<Value> {
  if (left.kind === "bool" && left.value === (e.kind === "or")) return left;
  return evalBinaryRight(e, left, e.rhs, row, env, m, applyBoolean);
}

// evalOrChain evaluates a left-deep OR chain — `a OR b OR c`, or an IN list's desugar (grammar.md
// §20) — iteratively down its left spine instead of recursing into each lhs, so the V8 stack it uses
// does not grow with the chain (cost.md §7). The charges and the short-circuit are exactly the
// recursive form's: every OR node on the spine is charged first (the recursion charges each on entry
// before descending into its lhs), then the operands are evaluated left to right, folding with the
// Kleene OR and stopping at the first TRUE, which is returned as is. A pending operand retains the
// fold as a continuation (resumeOrChain), like every other operator. Called for a node whose lhs is
// itself an OR; a plain `a OR b` keeps evalBooleanNode's form.
function evalOrChain(e: Of<"or">, row: Row, env: EvalEnv, m: Meter): EvalResult<Value> {
  const spine: Of<"or">[] = []; // root first
  let node: RExpr = e;
  while (node.kind === "or") {
    m.charge(operatorCost("or"));
    spine.push(node);
    node = node.lhs;
  }
  const left = evalExprMaybeSteps(node, row, env, m);
  return isPendingEval(left)
    ? resumeOrChain(spine, spine.length - 1, left, row, env, m)
    : foldOrChain(spine, spine.length - 1, left, row, env, m);
}

// foldOrChain folds acc (the value of everything left of spine[i].rhs) through the spine's rhs
// operands from i down to the root.
function foldOrChain(
  spine: Of<"or">[],
  i: number,
  acc: Value,
  row: Row,
  env: EvalEnv,
  m: Meter,
): EvalResult<Value> {
  for (; i >= 0; i--) {
    if (acc.kind === "bool" && acc.value === true) return acc;
    const right = evalExprMaybeSteps(spine[i]!.rhs, row, env, m);
    if (isPendingEval(right)) return resumeOrChainRight(spine, i, acc, right, row, env, m);
    acc = boolOr(acc, right);
  }
  return acc;
}

function* resumeOrChain(
  spine: Of<"or">[],
  i: number,
  left: Steps<Value>,
  row: Row,
  env: EvalEnv,
  m: Meter,
): Steps<Value> {
  const result = foldOrChain(spine, i, yield* left, row, env, m);
  return isPendingEval(result) ? yield* result : result;
}

function* resumeOrChainRight(
  spine: Of<"or">[],
  i: number,
  acc: Value,
  right: Steps<Value>,
  row: Row,
  env: EvalEnv,
  m: Meter,
): Steps<Value> {
  const result = foldOrChain(spine, i - 1, boolOr(acc, yield* right), row, env, m);
  return isPendingEval(result) ? yield* result : result;
}

// evalInList evaluates an `inList` (`x IN (…)`, grammar.md §20) exactly as its left-deep OR chain
// evaluates (cost.md §7f): one `or` charge per chain node — `n − 1` — before any operand, then the
// operands left to right, folding with the Kleene OR and stopping at the first TRUE, which is
// returned as is. A pending operand retains the fold as a continuation, as evalOrChain's does.
function evalInList(e: Of<"inList">, row: Row, env: EvalEnv, m: Meter): EvalResult<Value> {
  const operands = e.operands;
  for (let i = 1; i < operands.length; i++) m.charge(operatorCost("or"));
  const left = evalExprMaybeSteps(operands[0]!, row, env, m);
  return isPendingEval(left)
    ? resumeInList(operands, left, row, env, m)
    : foldInList(operands, 1, left, row, env, m);
}

// foldInList folds acc (the value of operands before i) through operands i onward.
function foldInList(
  operands: RExpr[],
  i: number,
  acc: Value,
  row: Row,
  env: EvalEnv,
  m: Meter,
): EvalResult<Value> {
  for (; i < operands.length; i++) {
    if (acc.kind === "bool" && acc.value === true) return acc;
    const right = evalExprMaybeSteps(operands[i]!, row, env, m);
    if (isPendingEval(right)) return resumeInListRight(operands, i, acc, right, row, env, m);
    acc = boolOr(acc, right);
  }
  return acc;
}

function* resumeInList(
  operands: RExpr[],
  left: Steps<Value>,
  row: Row,
  env: EvalEnv,
  m: Meter,
): Steps<Value> {
  const result = foldInList(operands, 1, yield* left, row, env, m);
  return isPendingEval(result) ? yield* result : result;
}

function* resumeInListRight(
  operands: RExpr[],
  i: number,
  acc: Value,
  right: Steps<Value>,
  row: Row,
  env: EvalEnv,
  m: Meter,
): Steps<Value> {
  const result = foldInList(operands, i + 1, boolOr(acc, yield* right), row, env, m);
  return isPendingEval(result) ? yield* result : result;
}

function applyBoolean(e: Of<"and" | "or">, left: Value, right: Value): Value {
  return e.kind === "and" ? boolAnd(left, right) : boolOr(left, right);
}

function* evalJsonGetNodeSteps(e: Of<"jsonGet">, row: Row, env: EvalEnv, m: Meter): Steps<Value> {
  // A jsonb accessor operator (`-> ->> #> #>>`, spec/design/json-sql-functions.md §1). One
  // operator_eval; the operands charge their own. The operators are STRICT — a NULL base or
  // argument propagates to SQL NULL.
  m.charge(COSTS.operatorEval);
  const bv = yield* evalExprSteps(e.base, row, env, m);
  const av = yield* evalExprSteps(e.arg, row, env, m);
  m.guard();
  if (bv.kind === "null" || av.kind === "null") return nullValue();
  if (bv.kind === "json") return jsonGetVerbatim(e.op, bv.text, av);
  if (bv.kind !== "jsonb")
    throw new Error("resolver guarantees a json/jsonb base for an accessor operator");
  const node = bv.node;
  // Locate the accessed node: a key (text) / index (int) for `-> ->>`, or a text[] path for
  // `#> #>>`. A NULL element inside the path array misses (PG).
  let accessed: JsonNode | null;
  if (e.op === "arrow" || e.op === "arrowText") {
    if (av.kind === "text") {
      accessed = getField(node, av.text);
    } else if (av.kind === "int") {
      accessed = getRootIndex(node, av.int); // a top-level scalar is its own element 0 (PG)
    } else {
      throw new Error("resolver guarantees a text/int arg for -> / ->>");
    }
  } else {
    // `#> #>>` — a text[] path.
    if (av.kind !== "array") throw new Error("resolver guarantees a text[] arg for #> / #>>");
    const steps: string[] = [];
    let nullStep = false;
    for (const el of av.elements) {
      if (el.kind === "null") {
        nullStep = true;
        break;
      }
      if (el.kind !== "text") throw new Error("a text[] path has text/NULL elements");
      steps.push(el.text);
    }
    accessed = nullStep ? null : getPath(node, steps);
  }
  // `-> #>` return the node as jsonb; `->> #>>` render it as text (a JSON null or a missing
  // access → SQL NULL).
  if (accessed === null) return nullValue();
  if (e.op === "arrow" || e.op === "hashArrow") return jsonbValue(accessed);
  const t = nodeToText(accessed);
  const out = t === null ? nullValue() : textValue(t);
  // Rendering a container escapes it, so it can grow: a growth kernel (cost.md §8.1, S5), free when
  // both operands are constant.
  if (isJsonContainer(accessed) && !(rexprIsConstant(e.base) && rexprIsConstant(e.arg))) {
    chargeOutput(m, out);
  }
  return out;
}

function* evalJsonContainsNodeSteps(
  e: Of<"jsonContains">,
  row: Row,
  env: EvalEnv,
  m: Meter,
): Steps<Value> {
  // `a @> b` jsonb deep containment (spec/design/json-sql-functions.md §1, J5). One
  // operator_eval; STRICT — a NULL operand yields SQL NULL.
  m.charge(COSTS.operatorEval);
  const av = yield* evalExprSteps(e.a, row, env, m);
  const bv = yield* evalExprSteps(e.b, row, env, m);
  m.guard();
  if (av.kind === "null" || bv.kind === "null") return nullValue();
  if (av.kind !== "jsonb" || bv.kind !== "jsonb")
    throw new Error("resolver guarantees jsonb operands for @> / <@");
  return { kind: "bool", value: jsonContainsKernel(av.node, bv.node) };
}

function* evalJsonHasKeyNodeSteps(
  e: Of<"jsonHasKey">,
  row: Row,
  env: EvalEnv,
  m: Meter,
): Steps<Value> {
  // `jsonb ? text` / `?| text[]` / `?& text[]` key-existence (json-sql-functions.md §1, J5).
  // One operator_eval; STRICT — a NULL base or argument yields SQL NULL.
  m.charge(COSTS.operatorEval);
  const bv = yield* evalExprSteps(e.base, row, env, m);
  const av = yield* evalExprSteps(e.arg, row, env, m);
  m.guard();
  if (bv.kind === "null" || av.kind === "null") return nullValue();
  if (bv.kind !== "jsonb") throw new Error("resolver guarantees a jsonb base for ? / ?| / ?&");
  const node = bv.node;
  let result: boolean;
  if (e.hasKeyKind === "one") {
    if (av.kind !== "text") throw new Error("resolver guarantees a text arg for ?");
    result = jsonHasKeyKernel(node, av.text);
  } else {
    // `?|` / `?&` — a text[] arg. A NULL element is SKIPPED by both (PG,
    // json-sql-functions.md §1.2): `'{"a":1}' ?& '{a,NULL}'` is true, `?& '{}'` is true for
    // every document, `?| '{}'` false.
    if (av.kind !== "array") throw new Error("resolver guarantees a text[] arg for ?| / ?&");
    const keys: string[] = [];
    for (const el of av.elements) {
      if (el.kind === "null") continue;
      if (el.kind !== "text") throw new Error("a text[] arg has text/NULL elements");
      keys.push(el.text);
    }
    if (e.hasKeyKind === "any") {
      result = keys.some((k) => jsonHasKeyKernel(node, k));
    } else {
      // "all"
      result = keys.every((k) => jsonHasKeyKernel(node, k));
    }
  }
  return { kind: "bool", value: result };
}

function* evalJsonConcatNodeSteps(
  e: Of<"jsonConcat">,
  row: Row,
  env: EvalEnv,
  m: Meter,
): Steps<Value> {
  // `a || b` jsonb concatenate / shallow-merge (json-sql-functions.md §1, J6). One
  // operator_eval; STRICT — a NULL operand yields SQL NULL.
  m.charge(COSTS.operatorEval);
  const av = yield* evalExprSteps(e.a, row, env, m);
  const bv = yield* evalExprSteps(e.b, row, env, m);
  m.guard();
  if (av.kind === "null" || bv.kind === "null") return nullValue();
  if (av.kind !== "jsonb" || bv.kind !== "jsonb")
    throw new Error("resolver guarantees jsonb operands for ||");
  // Wrapping a non-array operand can deepen the result (json.md §6.4).
  const out = jsonConcatKernel(av.node, bv.node);
  jsonCheckDepth(out);
  return growthResult(m, [e.a, e.b], jsonbValue(out));
}

function* evalJsonDeleteNodeSteps(
  e: Of<"jsonDelete">,
  row: Row,
  env: EvalEnv,
  m: Meter,
): Steps<Value> {
  // `jsonb - text|int|text[]` / `jsonb #- text[]` mutation deletes (json-sql-functions.md §1,
  // J6). One operator_eval; STRICT — a NULL base or argument yields SQL NULL.
  m.charge(COSTS.operatorEval);
  const bv = yield* evalExprSteps(e.base, row, env, m);
  const av = yield* evalExprSteps(e.arg, row, env, m);
  m.guard();
  if (bv.kind === "null" || av.kind === "null") return nullValue();
  if (bv.kind !== "jsonb") throw new Error("resolver guarantees a jsonb base for - / #-");
  const node = bv.node;
  let result: JsonNode;
  switch (e.deleteKind) {
    case "key":
      if (av.kind !== "text") throw new Error("resolver guarantees a text arg for - key");
      result = jsonDeleteKey(node, av.text);
      break;
    case "index":
      if (av.kind !== "int") throw new Error("resolver guarantees an int arg for - index");
      result = jsonDeleteIndex(node, av.int);
      break;
    case "keys":
      // A NULL key is skipped (PG).
      result = jsonDeleteKeys(node, jsonTextPathArg(av));
      break;
    default:
      // "path" — a NULL path element reached raises 22004 (PG).
      result = jsonDeletePathKernel(node, jsonTextPathArg(av));
      break;
  }
  return jsonbValue(result);
}

// A missing type is an unreadable spill slot. A composite's SQL null
// test must inspect its fields. Everything else needs only presence.
export function storedPresence(ty: ColType | undefined): boolean {
  return ty !== undefined && ty.kind !== "composite";
}

function evalIsNullNode(e: Of<"isNull">, row: Row, env: EvalEnv, m: Meter): EvalResult<Value> {
  m.charge(COSTS.operatorEval);
  if (e.operand.kind === "column") {
    const v = row[e.operand.index]!;
    if (v.kind === "unfetched" && storedPresence(v.ref.ty.cols[v.ref.ty.idx])) {
      // A deferred body is present. SQL NULL itself is never deferred.
      m.guard();
      return boolValue(e.negated);
    }
  }
  // PG's `IS [NOT] NULL` (spec/design/composite.md §5): for a composite the two are NOT
  // negations but the all-fields rule (one level deep, not recursive); a scalar follows the
  // ordinary rule. isNullTest folds both cases. Replaces the old `(v is null) !== negated`.
  return evalUnaryOperand(e, e.operand, row, env, m, applyIsNull);
}

function applyIsNull(e: Of<"isNull">, operand: Value, _env: EvalEnv, _m: Meter): Value {
  return { kind: "bool", value: isNullTest(operand, e.negated) };
}

function evalIsBoolNode(e: Of<"isBool">, row: Row, env: EvalEnv, m: Meter): EvalResult<Value> {
  m.charge(COSTS.operatorEval);
  return evalUnaryOperand(e, e.operand, row, env, m, applyIsBool);
}

// applyIsBool is a boolean test (grammar.md §66): a NULL operand fails IS TRUE and IS FALSE and
// passes IS UNKNOWN, so the result is never NULL.
function applyIsBool(e: Of<"isBool">, operand: Value, _env: EvalEnv, _m: Meter): Value {
  const holds =
    operand.kind === "bool" ? e.test === (operand.value ? "true" : "false") : e.test === "unknown";
  return { kind: "bool", value: holds !== e.negated };
}

function evalIsJsonNode(e: Of<"isJson">, row: Row, env: EvalEnv, m: Meter): EvalResult<Value> {
  m.charge(COSTS.operatorEval);
  return evalUnaryOperand(e, e.operand, row, env, m, applyIsJson);
}

function applyIsJson(e: Of<"isJson">, v: Value, _env: EvalEnv, _m: Meter): Value {
  let ok: boolean;
  switch (v.kind) {
    case "null":
      return nullValue(); // a NULL operand → NULL (never raises)
    // jsonb is always well-formed with unique keys; only the kind can fail.
    case "jsonb":
      ok = jsonPredKindMatches(v.node, e.jsonKind);
      break;
    // A string / json operand: parse (preserving duplicate keys); malformed → false. Only the
    // UNIQUE KEYS check reads string contents, so only it de-escapes (PG's need_escapes =
    // check_unique_keys): a `\u0000` or unpaired surrogate is then a parse failure → false
    // (json.md §4.2).
    case "json":
    case "text": {
      let node: JsonNode;
      try {
        node = e.uniqueKeys ? parsePreservingJson(v.text) : parseShapeJson(v.text);
      } catch {
        ok = false;
        break;
      }
      ok = jsonPredKindMatches(node, e.jsonKind) && !(e.uniqueKeys && jsonHasDuplicateKeys(node));
      break;
    }
    default:
      throw new Error("IS JSON: resolver restricts the operand to a string / json / jsonb value");
  }
  return { kind: "bool", value: ok !== e.negated };
}

function evalJsonCtorNode(e: Of<"jsonCtor">, row: Row, env: EvalEnv, m: Meter): EvalResult<Value> {
  m.charge(COSTS.operatorEval);
  return evalUnaryOperand(e, e.operand, row, env, m, applyJsonCtor);
}

function applyJsonCtor(e: Of<"jsonCtor">, v: Value, _env: EvalEnv, _m: Meter): Value {
  if (v.kind === "null") return nullValue(); // STRICT
  if (v.kind !== "text") {
    throw new Error("BUG: resolver restricts JSON() to a text operand");
  }
  // Validate the string is well-formed JSON (22P02 on malformed — propagated), preserving
  // duplicate keys so the optional UNIQUE KEYS check (22030) can see them. Only that check
  // de-escapes (PG's need_escapes = unique_keys, json.md §4.2).
  if (!e.uniqueKeys) {
    parseShapeJson(v.text);
    return jsonValue(v.text);
  }
  const node = parsePreservingJson(v.text);
  if (jsonHasDuplicateKeys(node)) {
    throw engineError("duplicate_json_object_key_value", "duplicate JSON object key value");
  }
  // The result is the verbatim input text as a `json` value (PG).
  return jsonValue(v.text);
}

function evalDistinctNode(e: Of<"distinct">, row: Row, env: EvalEnv, m: Meter): EvalResult<Value> {
  m.charge(COSTS.operatorEval);
  return evalBinaryOperands(e, e.lhs, e.rhs, row, env, m, applyDistinct);
}

function applyDistinct(e: Of<"distinct">, dl: Value, dr: Value, _env: EvalEnv, m: Meter): Value {
  // IS [NOT] DISTINCT FROM is a comparison: a decimal pair charges its size-scaled
  // decimal_work like "compare" (spec/design/cost.md §3 "decimal_work").
  m.charge(decimalWorkCost(decimalCmpWork(dl, dr) - 1));
  m.guard();
  const same = notDistinctFrom(dl, dr);
  // negated carries the NOT keyword: IS NOT DISTINCT FROM (negated) asks "are they
  // the same?"; IS DISTINCT FROM asks the opposite. Always a definite boolean — never
  // unknown (the null_safe discipline, functions.md §3).
  return { kind: "bool", value: same === e.negated };
}

function* evalLikeNodeSteps(e: Of<"like">, row: Row, env: EvalEnv, m: Meter): Steps<Value> {
  m.charge(COSTS.operatorEval);
  const subject = yield* evalExprSteps(e.lhs, row, env, m);
  const pattern = yield* evalExprSteps(e.rhs, row, env, m);
  // NULL propagates BEFORE the matcher runs, so a malformed pattern against a NULL operand
  // is still NULL, never 22025 (matches PG — grammar.md §22).
  if (subject.kind === "null" || pattern.kind === "null") return nullValue();
  // A bpchar subject matches its PADDED value (PostgreSQL's bpcharlike, bpchar.md §7).
  if ((subject.kind !== "text" && subject.kind !== "bpchar") || pattern.kind !== "text") {
    throw new Error("unreachable: resolver requires text LIKE operands");
  }
  let sub = subject.text;
  let pat = pattern.text;
  // ILIKE: simple-lowercase both sides under the engine casing regime (collation.md §16) before
  // matching — 1:1 folding so the matcher's _/length semantics survive.
  if (e.insensitive) {
    const prop = env.environment.property();
    sub = foldLowerSimple(sub, prop);
    pat = foldLowerSimple(pat, prop);
  }
  // negated carries NOT LIKE/ILIKE: matched !== negated flips for the NOT form.
  return { kind: "bool", value: likeMatch(sub, pat) !== e.negated };
}

function* evalRegexNodeSteps(e: Of<"regex">, row: Row, env: EvalEnv, m: Meter): Steps<Value> {
  m.charge(COSTS.operatorEval);
  const subject = yield* evalExprSteps(e.lhs, row, env, m);
  const pattern = yield* evalExprSteps(e.rhs, row, env, m);
  // NULL propagates BEFORE the matcher runs (regex.md §1) — a malformed pattern against a NULL
  // operand is still NULL, never 2201B.
  if (subject.kind === "null" || pattern.kind === "null") return nullValue();
  if ((subject.kind !== "text" && subject.kind !== "bpchar") || pattern.kind !== "text") {
    throw new Error("unreachable: resolver requires text regex operands");
  }
  // ~* (insensitive): simple-lowercase the subject under the engine casing regime (collation.md
  // §16). The constant pattern was folded at resolve; a non-constant pattern is folded below.
  const prop = e.insensitive ? env.environment.property() : undefined;
  const sub = e.insensitive ? foldLowerSimple(subject.text, prop) : subject.text;
  const subjCps = codePointsOf(sub);
  let matched: boolean;
  if (e.program !== null) {
    // Constant precompiled pattern: charge its regex_compile cost ONCE per statement execution
    // (on first eval), not per row (regex.md §5).
    if (!e.compileCharged) {
      e.compileCharged = true;
      m.charge(COSTS.regexCompile * BigInt(regexNinst(e.program)));
      m.guard();
    }
    matched = regexIsMatch(e.program, subjCps, m);
  } else {
    // Non-constant pattern: compile now (charging regex_compile) and run.
    const pat = e.insensitive ? foldRegexPattern(pattern.text, prop) : pattern.text;
    const prog = e.similar ? compileSimilar(pat) : compileRegex(pat);
    m.charge(COSTS.regexCompile * BigInt(regexNinst(prog)));
    m.guard();
    matched = regexIsMatch(prog, subjCps, m);
  }
  // negated carries !~ / !~*: matched !== negated flips for the negated form.
  return { kind: "bool", value: matched !== e.negated };
}

// similarSubstring is the SIMILAR substring substring(s, p, e) (regex.md §8f.3) over its evaluated
// arguments. The matcher is the precompiled one (its regex_compile charged once per execution, on
// first eval) or translated and compiled now, charging the translation's bytes (a growth kernel,
// cost.md §8.1) and the compile. A NULL pattern or escape is NULL before any translation; a NULL
// subject is NULL after it, so it does not hide a bad escape. The result is a slice of the subject.
function similarSubstring(e: Of<"regexFunc">, vals: Value[], m: Meter): Value {
  const [subject, pattern, escapeChar] = vals;
  if (pattern.kind !== "text" || escapeChar.kind !== "text") return nullValue();
  let sm: SimilarMatcher;
  if (e.similar) {
    sm = e.similar;
    if (!e.compileCharged) {
      e.compileCharged = true;
      m.charge(COSTS.regexCompile * BigInt(similarNinst(sm)));
      m.guard();
    }
  } else {
    chargeOutput(m, textValue(similarToEscape(pattern.text, escapeChar.text)));
    sm = compileSimilarMatcher(pattern.text, escapeChar.text);
    m.charge(COSTS.regexCompile * BigInt(similarNinst(sm)));
    m.guard();
  }
  if (subject.kind !== "text") return nullValue();
  const cps = codePointsOf(subject.text);
  const span = similarSubstringSpan(sm, cps, m);
  return span === null ? nullValue() : textValue(cpSlice(cps, span[0], span[1]));
}

function* evalRegexFuncNodeSteps(
  e: Of<"regexFunc">,
  row: Row,
  env: EvalEnv,
  m: Meter,
): Steps<Value> {
  m.charge(COSTS.operatorEval);
  // STRICT: evaluate every arg, then any NULL yields NULL (regex.md §8). The SIMILAR substring
  // yields NULL early only for a NULL constant and otherwise runs its checks first, so a NULL
  // subject does not hide a bad escape (regex.md §8f.3).
  const vals: Value[] = [];
  for (const a of e.args) vals.push(yield* evalExprSteps(a, row, env, m));
  const nullOut =
    e.func === "similar_substring"
      ? e.args.some((a) => a.kind === "constNull")
      : vals.some((v) => v.kind === "null");
  if (nullOut) return nullValue();
  if (e.func === "similar_substring") return similarSubstring(e, vals, m);
  const text = (v: Value): string => {
    if (v.kind !== "text") throw new Error("unreachable: resolver requires text regexp_* operands");
    return v.text;
  };
  const int = (v: Value): number => {
    if (v.kind !== "int")
      throw new Error("unreachable: resolver requires integer regexp_* operands");
    return Number(v.int);
  };
  const source = text(vals[0]);
  const pattern = text(vals[1]);
  // Per-function argument layout (regex.md §8 / §8b); the numeric defaults match PG.
  let replacement = "";
  let flags = "";
  let start = 1;
  let nth = 1;
  let endoption = 0;
  let subexpr = 0;
  switch (e.func) {
    case "replace":
      replacement = text(vals[2]);
      if (vals[3]) flags = text(vals[3]);
      break;
    case "match":
    case "like":
    case "split_to_array":
    case "matches":
    case "split_to_table":
      if (vals[2]) flags = text(vals[2]);
      break;
    case "count":
      if (vals[2]) start = int(vals[2]);
      if (vals[3]) flags = text(vals[3]);
      break;
    case "substr":
      if (vals[2]) start = int(vals[2]);
      if (vals[3]) nth = int(vals[3]);
      if (vals[4]) flags = text(vals[4]);
      if (vals[5]) subexpr = int(vals[5]);
      break;
    case "instr":
      if (vals[2]) start = int(vals[2]);
      if (vals[3]) nth = int(vals[3]);
      if (vals[4]) endoption = int(vals[4]);
      if (vals[5]) flags = text(vals[5]);
      if (vals[6]) subexpr = int(vals[6]);
      break;
  }
  // Numeric argument validation (regex.md §8b), BEFORE the pattern compiles (PG order: a bad
  // `start` beats a bad pattern). 22023 names the offending parameter.
  const badParam = (p: string, v: number): EngineError =>
    engineError("invalid_parameter_value", `invalid value for parameter "${p}": ${v}`);
  if (e.func === "count" || e.func === "substr" || e.func === "instr") {
    if (start < 1) throw badParam("start", start);
  }
  if (e.func === "substr" || e.func === "instr") {
    if (nth < 1) throw badParam("n", nth);
  }
  if (e.func === "instr" && endoption !== 0 && endoption !== 1)
    throw badParam("endoption", endoption);
  if ((e.func === "substr" || e.func === "instr") && subexpr < 0)
    throw badParam("subexpr", subexpr);
  // Validate flags: `i` and `g` are known, anything else is 2201B. Then (PG order) `g` on a
  // function that does not take it — all but regexp_replace / regexp_matches — is PostgreSQL's
  // 22023 (regex.md §8c).
  for (const c of flags) {
    if (c !== "i" && c !== "g") {
      throw engineError(
        "invalid_regular_expression",
        `invalid regular expression: invalid option "${c}"`,
      );
    }
  }
  const insensitive = flags.includes("i");
  const global = flags.includes("g");
  if (global && e.func !== "replace" && e.func !== "matches") {
    throw engineError(
      "invalid_parameter_value",
      `regexp_${e.func}() does not support the "global" option`,
    );
  }
  // The original-case subject (for output/captures) and the matched subject (folded when
  // case-insensitive — same length, so offsets carry over, regex.md §8).
  const origCps = codePointsOf(source);
  const prop = insensitive ? env.environment.property() : undefined;
  const matchCps = insensitive ? codePointsOf(foldLowerSimple(source, prop)) : origCps;
  let prog: RegexProgram;
  if (e.program !== null) {
    if (!e.compileCharged) {
      e.compileCharged = true;
      m.charge(COSTS.regexCompile * BigInt(regexNinst(e.program)));
      m.guard();
    }
    prog = e.program;
  } else {
    const pat = insensitive ? foldRegexPattern(pattern, prop) : pattern;
    prog = compileRegex(pat);
    m.charge(COSTS.regexCompile * BigInt(regexNinst(prog)));
    m.guard();
  }
  // 0-based search start; clamp to len+1 (a start past len+1 never enters the iteration loop →
  // 0 / NULL, the PG rule, regex.md §8b).
  const start0 = Math.min(start - 1, matchCps.length + 1);
  switch (e.func) {
    case "replace": {
      const repl = codePointsOf(replacement);
      return {
        kind: "text",
        text: regexpReplaceText(prog, matchCps, origCps, repl, global, m),
      };
    }
    case "match":
      return regexpCaptureArrays(prog, matchCps, origCps, false, m)[0] ?? nullValue();
    case "like":
      return boolValue(regexIsMatch(prog, matchCps, m));
    case "split_to_array":
    case "split_to_table":
      return arrayValue(
        regexpSplitPieces(prog, matchCps, origCps, m).map(
          (p): Value => ({ kind: "text", text: p }),
        ),
      );
    case "matches":
      // The SRF transport: one text[] capture array per match.
      return arrayValue(regexpCaptureArrays(prog, matchCps, origCps, global, m));
    case "count":
      return intValue(BigInt(regexpCount(prog, matchCps, start0, m)));
    default: {
      // substr / substring / instr — each finds the N-th match's subexpr span.
      const caps = regexpNthMatch(prog, matchCps, start0, nth, m);
      const noMatch = (): Value => (e.func !== "instr" ? nullValue() : intValue(0n));
      if (caps === null) return noMatch();
      // substring(text, text) reports the first capture group when the pattern has one, else the
      // whole match (regex.md §8e).
      if (e.func === "substring" && prog.ngroups > 0) subexpr = 1;
      // `subexpr` selects the whole match (0) or a capture group; out of range (> group count)
      // or a non-participating group (-1) → NULL / 0. A pattern with NO capture group has one
      // "subexpression" — the whole match — so subexpr 1 selects it there (PG setup_regexp_matches
      // falls back to npatterns = 1; regex.md §8b).
      if (prog.ngroups === 0 && subexpr === 1) subexpr = 0;
      if (subexpr > prog.ngroups) return noMatch();
      const si = 2 * subexpr;
      const s2 = regexSlot(prog, caps, si);
      const e2 = regexSlot(prog, caps, si + 1);
      if (s2 < 0 || e2 < 0) return noMatch();
      if (e.func !== "instr") {
        return { kind: "text", text: cpSlice(origCps, s2, e2) };
      }
      // endoption 0 → first-char position, 1 → after-last-char (1-based).
      return intValue(BigInt(endoption === 0 ? s2 + 1 : e2 + 1));
    }
  }
}

function evalCasingNode(e: Of<"casing">, row: Row, env: EvalEnv, m: Meter): EvalResult<Value> {
  m.charge(COSTS.operatorEval);
  return evalUnaryOperand(e, e.arg, row, env, m, applyCasing);
}

function applyCasing(e: Of<"casing">, v: Value, env: EvalEnv, _m: Meter): Value {
  if (v.kind === "null") return nullValue();
  if (v.kind !== "text") {
    throw new Error("unreachable: resolver requires text upper/lower operand");
  }
  return textValue(foldCase(v.text, e.upper, env.environment.property()));
}

function* evalAtTimeZoneNodeSteps(
  e: Of<"atTimeZone">,
  row: Row,
  env: EvalEnv,
  m: Meter,
): Steps<Value> {
  m.charge(COSTS.operatorEval);
  const zv = yield* evalExprSteps(e.zone, row, env, m);
  const vv = yield* evalExprSteps(e.value, row, env, m);
  if (zv.kind === "null" || vv.kind === "null") return nullValue();
  if (zv.kind !== "text") throw new Error("unreachable: resolver requires a text zone");
  if (vv.kind !== "timestamp" && vv.kind !== "timestamptz") {
    throw new Error("unreachable: resolver requires a timestamp/timestamptz value");
  }
  m.charge(COSTS.timezone);
  m.guard();
  const micros = vv.micros;
  // ±infinity passes through unchanged (PG): no zone offset applies, zone not validated.
  if (micros === POS_INFINITY || micros === NEG_INFINITY) {
    return e.toTimestamptz ? timestamptzValue(micros) : timestampValue(micros);
  }
  const zr = resolveZone(zv.text, env.environment);
  if (zr === undefined) {
    throw engineError("invalid_parameter_value", `time zone "${zv.text}" not recognized`);
  }
  return e.toTimestamptz
    ? timestamptzValue(localToInstantMicros(zr, micros))
    : timestampValue(instantToLocalMicros(zr, micros));
}

function* evalDateTruncNodeSteps(
  e: Of<"dateTrunc">,
  row: Row,
  env: EvalEnv,
  m: Meter,
): Steps<Value> {
  m.charge(COSTS.operatorEval);
  const uv = yield* evalExprSteps(e.unit, row, env, m);
  const vv = yield* evalExprSteps(e.value, row, env, m);
  const zv = e.zone !== null ? yield* evalExprSteps(e.zone, row, env, m) : null;
  if (uv.kind === "null" || vv.kind === "null" || (zv !== null && zv.kind === "null")) {
    return nullValue();
  }
  if (uv.kind !== "text") throw new Error("unreachable: resolver requires a text unit");
  const unitS = uv.text;
  if (vv.kind === "timestamp") return timestampValue(dateTruncMicros(unitS, vv.micros, false));
  if (vv.kind === "interval") return intervalValue(dateTruncInterval(unitS, vv.iv));
  if (vv.kind === "timestamptz") {
    const mc = vv.micros;
    if (mc === POS_INFINITY || mc === NEG_INFINITY) {
      dateTruncMicros(unitS, mc, true); // still validate the unit
      return timestamptzValue(mc);
    }
    let zr: ZoneRef;
    if (zv !== null) {
      if (zv.kind !== "text") throw new Error("unreachable: resolver requires a text zone");
      const r = resolveZone(zv.text, env.environment);
      if (r === undefined) {
        throw engineError("invalid_parameter_value", `time zone "${zv.text}" not recognized`);
      }
      zr = r;
    } else {
      zr = env.exec.session.timeZone;
    }
    m.charge(COSTS.timezone);
    m.guard();
    const local = instantToLocalMicros(zr, mc);
    const trunc = dateTruncMicros(unitS, local, true);
    return timestamptzValue(localToInstantMicros(zr, trunc));
  }
  throw new Error("unreachable: resolver restricts date_trunc to ts/tstz/interval");
}

function* evalExtractNodeSteps(e: Of<"extract">, row: Row, env: EvalEnv, m: Meter): Steps<Value> {
  m.charge(COSTS.operatorEval);
  const vv = yield* evalExprSteps(e.value, row, env, m);
  if (vv.kind === "null") return nullValue();
  let src: ExtractSrc;
  if (vv.kind === "timestamp") src = { kind: "ts", micros: vv.micros };
  else if (vv.kind === "date") src = { kind: "date", days: vv.days };
  else if (vv.kind === "time") src = { kind: "time", micros: vv.micros };
  else if (vv.kind === "interval") src = { kind: "interval", iv: vv.iv };
  else if (vv.kind === "timestamptz") {
    const mc = vv.micros;
    // `epoch` is zone-independent (the instant); every other field decomposes in the session zone
    // — so only the zone-consulting fields charge `timezone`.
    if (e.field === "epoch" || mc === POS_INFINITY || mc === NEG_INFINITY) {
      src = { kind: "tstz", instant: mc, local: mc, offsetSecs: 0n };
    } else {
      const zr = env.exec.session.timeZone;
      m.charge(COSTS.timezone);
      m.guard();
      const local = instantToLocalMicros(zr, mc);
      const secs = mc >= 0n ? mc / 1_000_000n : -((-mc + 999_999n) / 1_000_000n);
      const off = BigInt(offsetAtRef(zr, secs).utoff);
      src = { kind: "tstz", instant: mc, local, offsetSecs: off };
    }
  } else {
    throw new Error("unreachable: resolver restricts EXTRACT to ts/tstz/date/interval");
  }
  // An oscillating field of a ±infinity source is NULL (timezones.md §9.2).
  const d = extractField(e.field, src);
  return d === null ? nullValue() : decimalValue(d);
}

function evalDateConvertNode(
  e: Of<"dateConvert">,
  row: Row,
  env: EvalEnv,
  m: Meter,
): EvalResult<Value> {
  m.charge(COSTS.operatorEval);
  return evalUnaryOperand(e, e.inner, row, env, m, applyDateConvert);
}

function applyDateConvert(e: Of<"dateConvert">, v: Value, env: EvalEnv, m: Meter): Value {
  if (v.kind === "null") return nullValue();
  return evalDateConvert(v, e.to, env, m);
}

function evalDateClockNode(e: Of<"dateClock">, env: EvalEnv, m: Meter): Value {
  // A clock-relative date literal ('today'/'now'/'tomorrow'/'yesterday' — date.md §6): the
  // transaction clock's day in the session zone + offsetDays. STABLE — the clock is read once
  // per transaction, so every evaluation in the transaction yields the same day.
  m.charge(COSTS.operatorEval);
  return dateClockValue(env.exec, env.rng, env.environment, m, e.offsetDays);
}

function* evalCaseNodeSteps(e: Of<"case">, row: Row, env: EvalEnv, m: Meter): Steps<Value> {
  // CASE is a sanctioned short-circuit (cost.md §3), like AND / OR and COALESCE: conditions are
  // evaluated in order and evaluation STOPS at the first TRUE — a FALSE or NULL/UNKNOWN
  // condition falls through, and later arms (and their results) are NOT evaluated. Required
  // for PG semantics (e.g. `CASE WHEN a=0 THEN 0 ELSE 1/a END` must not divide by zero).
  // Charge the node, then only the conditions up to the match plus the selected result.
  m.charge(COSTS.operatorEval);
  for (const arm of e.arms) {
    const cv = yield* evalExprSteps(arm.cond, row, env, m);
    if (cv.kind === "bool" && cv.value) {
      return coerceCaseValue(yield* evalExprSteps(arm.result, row, env, m), e.coerceDecimal);
    }
  }
  return coerceCaseValue(yield* evalExprSteps(e.els, row, env, m), e.coerceDecimal);
}

function* evalCoalesceNodeSteps(e: Of<"coalesce">, row: Row, env: EvalEnv, m: Meter): Steps<Value> {
  // COALESCE shares CASE's sanctioned short-circuit (cost.md §3): charge the node, then
  // evaluate arguments left to right — each at most ONCE — stopping at the first non-NULL,
  // which is the result. All-NULL → NULL. Later arguments are never evaluated, so an error
  // (or cost) in an unreached argument does not surface (grammar.md §51).
  m.charge(COSTS.operatorEval);
  for (const a of e.args) {
    const v = yield* evalExprSteps(a, row, env, m);
    if (v.kind !== "null") {
      return coerceCaseValue(v, e.coerceDecimal);
    }
  }
  return nullValue();
}

function* evalGreatestLeastNodeSteps(
  e: Of<"greatestLeast">,
  row: Row,
  env: EvalEnv,
  m: Meter,
): Steps<Value> {
  // GREATEST/LEAST is EAGER (grammar.md §52): charge the node, then evaluate EVERY argument
  // (all must be, to be compared — GREATEST(1, 1/0) traps). NULL arguments are ignored; the
  // running winner is the max (greatest) or min (least) under the unified type's total order
  // (valueCmp, or collation for text). All-NULL → NULL. Non-NULL values are coerced to the
  // unified type (integer → decimal) before comparison so the comparator sees a single type.
  // Each comparison after the first charges its size-scaled work (decimalWork / varlenCompare /
  // collate), the same metering an explicit `<` chain would — the untrusted-query bound (§13).
  m.charge(COSTS.operatorEval);
  let best: Value | null = null;
  for (const a of e.args) {
    const cv = coerceCaseValue(yield* evalExprSteps(a, row, env, m), e.coerceDecimal);
    if (cv.kind === "null") continue;
    if (best === null) {
      best = cv;
      continue;
    }
    let c: number;
    const pair = e.collation !== null ? stringPair(cv, best) : null;
    if (e.collation !== null && pair !== null) {
      m.charge(COSTS.collate * BigInt(Array.from(pair[0]).length + Array.from(pair[1]).length));
      m.guard();
      c = collatedCmp(e.collation, pair[0], pair[1]);
    } else if (e.collation !== null && cv.kind === "array" && best.kind === "array") {
      c = collatedArrayCmp(e.collation, cv, best, m);
    } else {
      m.charge(decimalWorkCost(decimalCmpWork(cv, best) - 1));
      m.charge(varlenCompareCost(varlenCompareWork(cv, best) - 1));
      m.guard();
      c = valueCmp(cv, best);
    }
    if ((e.greatest && c > 0) || (!e.greatest && c < 0)) {
      best = cv;
    }
  }
  return best ?? nullValue();
}

function evalNullIfNode(e: Of<"nullIf">, row: Row, env: EvalEnv, m: Meter): EvalResult<Value> {
  // NULLIF is EAGER (grammar.md §58): charge the node, evaluate a then b (both, always —
  // NULLIF(1, 1/0) traps), then compare them as `=` does, charging the same size-scaled work
  // (decimalWork / varlenCompare). Equal → NULL; otherwise — including when either side is NULL —
  // the result is a.
  m.charge(COSTS.operatorEval);
  return evalBinaryOperands(e, e.args[0]!, e.args[1]!, row, env, m, applyNullIf);
}

function applyNullIf(e: Of<"nullIf">, a: Value, b: Value, _env: EvalEnv, m: Meter): Value {
  m.charge(decimalWorkCost(decimalCmpWork(a, b) - 1));
  m.charge(varlenCompareCost(varlenCompareWork(a, b) - 1));
  m.guard();
  // A mixed-width float pair compares at f64 (the implicit f32 → f64 cast).
  const widen = (v: Value): Value => (e.widenFloat && v.kind === "f32" ? float64Value(v.value) : v);
  if (eq3(widen(a), widen(b)) === "true") return nullValue();
  return coerceCaseValue(a, e.coerceDecimal);
}

// evalHostFuncNode evaluates a host-defined scalar function call (spec/design/extensibility.md §4.2 /
// §5.1): the injection seam. The kernel is reached BY ID through the frozen registry — the path the
// compiled scalarFunc dispatch cannot offer a host. Like every node it runs as ordinary calls and
// builds a continuation only when an argument suspends (resumeHostArgs), so a call that needs no
// asynchronous step makes no generator (§4.2.1 "The call path's floor"); its arguments go to a
// reusable call frame of the function's, so it allocates no argument storage either.
function evalHostFuncNode(e: Of<"hostFunc">, row: Row, env: EvalEnv, m: Meter): EvalResult<Value> {
  const hf = e.fn;
  // The declared static cost (cost.md §6 design (a)), charged once per call; arguments charge
  // their own. Guard immediately after (the size-scaled-charge discipline) so a large declared
  // weight aborts BEFORE the kernel runs.
  m.charge(hf.cost);
  m.guard();
  // The kernel's outcome for this row: prefetched by the site's batch (§4.2.1 — speculative
  // batch, scalar replay; a prefetched error is thrown by take, after the row's size-scaled cost,
  // measured by the prefetch, is charged and guarded where the batch-of-one call charges it), or a
  // batch-of-one call when it has none. A prefetched outcome proves every argument is trivially
  // evaluable (free, cannot raise), and non-NULL on this row for a strict call, so evaluating them
  // again here would charge nothing, raise nothing, and not short-circuit — the replay skips it.
  const batch = env.hostBatch;
  if (batch !== undefined) {
    const taken = batch.take(e, m);
    if (taken !== undefined) return hostCallResult(e, hf, taken);
  }
  // STRICT (the default, and every registered cast): every argument is evaluated, then a NULL one
  // yields NULL before the kernel runs (§4.2), exactly like the built-in scalar-function arm. A
  // function declared non-strict receives its NULL arguments (builtin-registration.md §3.1 item 3).
  const frame = hf.takeFrame(e.args.length);
  const args = frame.args;
  for (let i = 0; i < args.length; i++) {
    const v = evalExprMaybeSteps(e.args[i]!, row, env, m);
    if (isPendingEval(v)) return resumeHostArgs(e, hf, frame, i, v, row, env, m);
    args[i] = v;
  }
  return finishHostCall(e, hf, frame, env, m);
}

// resumeHostArgs continues a host call whose argument i suspended: the frame stays out of the free
// list until the call ends.
function* resumeHostArgs(
  e: Of<"hostFunc">,
  hf: HostFuncEntry,
  frame: HostCallFrame,
  i: number,
  pending: Steps<Value>,
  row: Row,
  env: EvalEnv,
  m: Meter,
): Steps<Value> {
  const args = frame.args;
  args[i] = yield* pending;
  for (let k = i + 1; k < args.length; k++) args[k] = yield* evalExprSteps(e.args[k]!, row, env, m);
  return finishHostCall(e, hf, frame, env, m);
}

// finishHostCall calls the kernel over the frame's evaluated arguments — NULL when one is NULL and
// the call is strict — after charging the function's size-scaled cost over them (extensibility.md
// §9 design (b)), guarded before the kernel.
function finishHostCall(
  e: Of<"hostFunc">,
  hf: HostFuncEntry,
  frame: HostCallFrame,
  env: EvalEnv,
  m: Meter,
): Value {
  if (e.strict) {
    for (const v of frame.args) {
      if (v.kind === "null") {
        hf.releaseFrame(frame);
        return nullValue(); // NULL propagates
      }
    }
  }
  hf.chargeSize(m, frame.args);
  // A prepare hook's charge reaches the statement at the call's first kernel call, and its error is
  // the call's there (host_prepare.ts).
  const info = e.info ?? null;
  if (info !== null && info.prep !== null) info.prep.settle(m);
  frame.ctx.bindFunc(hf, env.exec, env.rng, m, e.coll, info, false);
  return hostCallResult(e, hf, hf.callFrame(frame, e.argTypes));
}

// hostCallResult checks a kernel's result for this row (a host window function's too,
// host_window.ts).
export function hostCallResult(e: Of<"hostFunc">, hf: HostFuncEntry, out: Value): Value {
  // A generic function's result is checked against the type its call's binding decided
  // (extensibility.md §4.2.6), its integer widths included.
  if (e.res !== undefined) return checkGenericResult(hf, out, e.res);
  // Defend jed's own strict type system against a misbehaving host kernel (CLAUDE.md §13 — the
  // host owns its consequences, but a wrong-typed value must never reach jed's codecs /
  // comparators): the returned value must be NULL or match the declared scalar result type, and a
  // host value is bound to the declared type's entry in place.
  out = checkHostResult(hf.result, out);
  // An integer must also fit the declared width: the "int" value is one bigint carrier for
  // i16/i32/i64, so a kernel declared `-> i32` returning 2^40 matches the type above yet would
  // leak an out-of-range i32 into comparisons / casts / key encodings. Trap 22003 here, on this
  // row, exactly as a built-in's result-boundary check does.
  if (out.kind === "int" && typeof hf.result === "string" && !inRange(hf.result, out.int)) {
    throw overflow(hf.result);
  }
  return out;
}

// Only direct built-in calls on verbatim string payloads can read the
// recorded byte length. Text length counts code points, and bit_length
// on bpchar goes through a padding-stripping cast (large-values.md §20).
export function storedLength(e: Of<"scalarFunc">, ty: ColType | undefined): boolean {
  if (
    e.kreg !== undefined ||
    ty?.kind !== "scalar" ||
    !stringPayload(ty) ||
    e.args.length !== 1 ||
    e.args[0]!.kind !== "column"
  )
    return false;
  if (e.func === "length") return ty.host === BYTEA_HOST;
  if (e.func !== "octet_length" && e.func !== "bit_length") return false;
  return ty.host === undefined || ty.host === BYTEA_HOST;
}

function evalScalarFuncNode(
  e: Of<"scalarFunc">,
  row: Row,
  env: EvalEnv,
  m: Meter,
): EvalResult<Value> {
  // Charge before arguments, whose strict NULL rule still stops at the first NULL.
  m.charge(COSTS.operatorEval);
  const arg = e.args[0];
  if (arg?.kind === "column") {
    const v = row[arg.index]!;
    if (v.kind === "unfetched" && storedLength(e, v.ref.ty.cols[v.ref.ty.idx])) {
      m.guard(); // The normal column evaluation checkpoint, without resolving the slot.
      const n = bufferedPayloadLen(v.ref);
      return intValue(BigInt(e.func === "bit_length" ? n * 8 : n));
    }
  }
  return evalCallOperands(e, e.args, row, env, m, applyScalarFunc, e.func !== "quote_nullable");
}

function applyScalarFunc(e: Of<"scalarFunc">, vals: Value[], env: EvalEnv, m: Meter): Value {
  // quote_nullable is the one NON-STRICT scalar function: a NULL argument yields the text
  // 'NULL', not a propagated NULL, so it runs before the strict NULL check below
  // (string-functions.md §3).
  if (e.func === "quote_nullable") {
    const v = vals[0]!;
    const out = textValue(
      v.kind === "null" ? "NULL" : quoteLiteralText((v as { text: string }).text),
    );
    // A growth kernel: quoting doubles every quote (cost.md §8.1).
    return growthResult(m, e.args, out);
  }
  if (e.func === "make_interval") {
    // make_interval — six integer components plus the f64 secs. years/months → months
    // field (×12), weeks/days → days field (×7), hours/mins/secs → micros; an i32/i64 field
    // overflow traps 22008 (functions.md §11). The one float step (secs → micros) is
    // correctly-rounded + deterministic, so the interval is in-contract. A f32 secs reads
    // as its exact f64 value (.value holds the binary64 of either width).
    const geti = (k: number): bigint => (vals[k] as { int: bigint }).int;
    const secMicros = f64ToMicros((vals[6] as { value: number }).value);
    return intervalValue(
      makeInterval(geti(0), geti(1), geti(2), geti(3), geti(4), geti(5), secMicros),
    );
  }
  if (e.func === "make_timestamp" || e.func === "make_timestamptz") {
    // make_timestamp / make_timestamptz — the make_interval siblings (functions.md §11).
    // Assemble the wall clock from the five integer fields + the f64 sec (an out-of-range field
    // traps 22008). make_timestamptz then interprets that wall clock in a zone (the session zone
    // for the 6-arg form, the trailing timezone text for the 7-arg form), charging one timezone
    // unit like AT TIME ZONE; an unrecognized explicit zone is 22023. A f32 sec reads as its
    // exact f64 value (.value holds the binary64 of either width).
    const geti = (k: number): bigint => (vals[k] as { int: bigint }).int;
    const wall = makeTimestamp(
      geti(0),
      geti(1),
      geti(2),
      geti(3),
      geti(4),
      (vals[5] as { value: number }).value,
    );
    if (e.func === "make_timestamp") return timestampValue(wall);
    // make_timestamptz: interpret the wall clock in a zone → a UTC instant.
    m.charge(COSTS.timezone);
    m.guard();
    if (vals.length === 7) {
      const zoneStr = (vals[6] as { text: string }).text;
      const z = resolveMakeTimestamptzZone(env.environment, zoneStr);
      return timestamptzValue(localToInstantMicros(z, wall));
    }
    return timestamptzValue(localToInstantMicros(env.exec.session.timeZone, wall));
  }
  if (e.func === "make_date") {
    // make_date(year, month, day) — the make_timestamp sibling (functions.md §11): a negative
    // year is BC; year zero / a bad field / an out-of-range day count traps 22008.
    const geti = (k: number): bigint => (vals[k] as { int: bigint }).int;
    return dateValue(makeDate(geti(0), geti(1), geti(2)));
  }
  if (e.func === "make_time") {
    // make_time(hour, min, sec) (spec/design/time.md §8): PG's float_time_overflows bounds; sec
    // folds to µs like make_timestamp's. A f32 sec reads as its exact f64 value.
    const geti = (k: number): bigint => (vals[k] as { int: bigint }).int;
    return timeValue(makeTime(geti(0), geti(1), (vals[2] as { value: number }).value));
  }
  if (e.func === "localtime" || e.func === "localtimestamp") {
    // LOCALTIME / LOCALTIMESTAMP (functions.md §12, time.md §8): the transaction clock read as a
    // session-zone wall clock — one timezone unit.
    const zr = env.exec.session.timeZone;
    m.charge(COSTS.timezone);
    m.guard();
    const clock = env.rng.transactionClockMicros(env.environment);
    const local = instantToLocalMicros(zr, clock);
    return e.func === "localtime" ? timeValue(timeOfDay(local)) : timestampValue(local);
  }
  if (e.func === "current_date") {
    // CURRENT_DATE (functions.md §12, date.md §6): the transaction clock's day in the session
    // zone — the 'today' literal as a function. STABLE; dateClockValue charges the timezone
    // unit.
    return dateClockValue(env.exec, env.rng, env.environment, m, 0n);
  }
  if (e.func === "date_part") {
    // date_part(field, source) — the float8-returning EXTRACT twin (timezones.md §9.2): the
    // shared extract kernel, then decimal → f64. The field is a RUNTIME text value
    // (case-insensitive, validated here — 22023 unrecognized / 0A000 unsupported-for-type,
    // like date_trunc's unit). A date source WIDENS TO MIDNIGHT and the timestamp matrix
    // applies (PG defines date_part(text, date) over ::timestamp — so 'hour' is 0 where
    // EXTRACT over a date is 0A000); the widen traps 22008 past the timestamp range. A
    // timestamptz source decomposes in the session zone with EXTRACT's exact selective
    // timezone charge. NULL propagation is the blanket case above.
    const field = lowerUnit((vals[0] as { text: string }).text);
    const sv = vals[1]!;
    let src: ExtractSrc;
    if (sv.kind === "date") {
      src = { kind: "ts", micros: dateMidnightMicros(sv.days) };
    } else if (sv.kind === "timestamp") {
      src = { kind: "ts", micros: sv.micros };
    } else if (sv.kind === "interval") {
      src = { kind: "interval", iv: sv.iv };
    } else if (sv.kind === "time") {
      src = { kind: "time", micros: sv.micros };
    } else if (sv.kind === "timestamptz") {
      const mc = sv.micros;
      if (field === "epoch" || mc === POS_INFINITY || mc === NEG_INFINITY) {
        src = { kind: "tstz", instant: mc, local: mc, offsetSecs: 0n };
      } else {
        const zr = env.exec.session.timeZone;
        m.charge(COSTS.timezone);
        m.guard();
        const local = instantToLocalMicros(zr, mc);
        const secs = mc >= 0n ? mc / 1_000_000n : -((-mc + 999_999n) / 1_000_000n);
        const off = BigInt(offsetAtRef(zr, secs).utoff);
        src = { kind: "tstz", instant: mc, local, offsetSecs: off };
      }
    } else {
      throw new Error("unreachable: resolver restricts date_part to date/ts/tstz/interval");
    }
    if (src.kind === "ts" || src.kind === "tstz") {
      const local = src.kind === "ts" ? src.micros : src.local;
      if (canonicalField(field) === "julian" && local !== POS_INFINITY && local !== NEG_INFINITY) {
        // PG's float8 julian formula, not the numeric value converted (timezones.md §9.2).
        return float64Value(datePartJulian(local));
      }
    }
    // Over a ±infinity source PG's float8 result carries what EXTRACT's numeric cannot:
    // ±Infinity for a monotonic field, NULL for an oscillating one (timezones.md §9.2).
    const out = extractPart(field, src);
    if (out.kind === "null") return nullValue();
    if (out.kind === "infinite") return float64Value(out.negative ? -Infinity : Infinity);
    const f = Number(out.dec.render());
    if (!Number.isFinite(f)) throw overflow("f64");
    return float64Value(f);
  }
  // interval normalizers (spec/design/interval.md §5.1). The NULL-input case is already
  // handled above.
  if (e.func === "justify_hours") {
    return intervalValue(justifyHours((vals[0] as { iv: Interval }).iv));
  }
  if (e.func === "justify_days") {
    return intervalValue(justifyDays((vals[0] as { iv: Interval }).iv));
  }
  if (e.func === "justify_interval") {
    return intervalValue(justifyInterval((vals[0] as { iv: Interval }).iv));
  }
  // age (spec/design/interval.md §5.2). The one-argument form is PG's SQL wrapper
  // age(CURRENT_DATE::timestamp[tz], x): the transaction clock's day in the session zone
  // (dateClockValue charges one timezone unit), widened to midnight — for timestamptz, midnight
  // read in the session zone (one more timezone unit). A timestamptz pair then decomposes each
  // finite operand in the session zone (one timezone unit each); any ±infinity operand traps
  // 22008 before any decomposition. The NULL-input case is already handled above.
  if (e.func === "age") {
    let x = vals[0]! as { kind: string; micros: bigint };
    let dt1: bigint;
    if (vals.length === 1) {
      const today = dateClockValue(env.exec, env.rng, env.environment, m, 0n) as {
        days: bigint;
      };
      dt1 = dateMidnightMicros(today.days);
      if (x.kind === "timestamptz") {
        m.charge(COSTS.timezone);
        m.guard();
        dt1 = localToInstantMicros(env.exec.session.timeZone, dt1);
      }
    } else {
      dt1 = x.micros;
      x = vals[1]! as { kind: string; micros: bigint };
    }
    const dt2 = x.micros;
    ageRejectInfinite(dt1, dt2);
    let local1 = dt1;
    let local2 = dt2;
    if (x.kind === "timestamptz") {
      const zr = env.exec.session.timeZone;
      m.charge(COSTS.timezone);
      m.guard();
      local1 = instantToLocalMicros(zr, dt1);
      m.charge(COSTS.timezone);
      m.guard();
      local2 = instantToLocalMicros(zr, dt2);
    }
    return intervalValue(age(dt1, dt2, local1, local2));
  }
  // uuid extractors (spec/design/functions.md §12): pure bit inspection; NULL for a non-RFC
  // variant (and, for the timestamp, any version other than 1/7). The NULL-input case is
  // already handled above.
  if (e.func === "uuid_extract_version") {
    const ver = uuidExtractVersion((vals[0] as { body: Uint8Array }).body);
    return ver === null ? nullValue() : intValue(ver);
  }
  if (e.func === "uuid_extract_timestamp") {
    const mc = uuidExtractTimestampMicros((vals[0] as { body: Uint8Array }).body);
    return mc === null ? nullValue() : timestamptzValue(mc);
  }
  // uuid generators (spec/design/entropy.md §3): draw from the per-statement seam (env.rng),
  // advancing the PRNG/counter. The NULL-arg case is handled above.
  if (e.func === "uuidv4") {
    return uuidHostValue(env.rng.uuidV4(env.environment));
  }
  if (e.func === "uuidv7") {
    const clock = env.rng.statementClockMicros(env.environment);
    // The optional interval arg shifts the embedded instant via the existing calendar-aware
    // timestamptz arithmetic — in the session zone, as PG's timestamptz_pl_interval does, each
    // calendar step charging one timezone unit (entropy.md §4, interval.md §5).
    let shifted = clock;
    if (vals.length === 1) {
      const iv = (vals[0] as { iv: Interval }).iv;
      const n = tsShiftZoneConsults(clock, iv);
      if (n !== 0n) {
        m.charge(n * COSTS.timezone);
        m.guard();
      }
      shifted = tsShiftZoned(clock, iv, false, env.exec.session.timeZone);
    }
    return uuidHostValue(env.rng.uuidV7(env.environment, shifted));
  }
  // current-time functions (spec/design/entropy.md §1): now() reads the transaction clock, resolved
  // ONCE per transaction and reused (STABLE); clock_timestamp() reads the seam on every call
  // (VOLATILE). Both return the seam's micros directly as timestamptz.
  if (e.func === "now") {
    return timestamptzValue(env.rng.transactionClockMicros(env.environment));
  }
  if (e.func === "clock_timestamp") {
    return timestamptzValue(env.rng.clockNowMicros(env.environment));
  }
  // Sequence value functions (spec/design/sequences.md §4/§6). nextval charges an additional
  // sequence_advance unit (the catalog-tuple read+rewrite) and mutates the per-statement pending
  // state; currval is a pure session-state read. The NULL-arg case is handled above (propagates).
  if (e.func === "nextval") {
    m.charge(COSTS.sequenceAdvance);
    // The text names the sequence as one identifier (grammar.md §3; 42602 when malformed).
    return intValue(env.exec.seqNextval(parseNameText((vals[0] as { text: string }).text)));
  }
  if (e.func === "currval") {
    return intValue(env.exec.seqCurrval(parseNameText((vals[0] as { text: string }).text)));
  }
  // setval charges sequence_advance (it rewrites the catalog tuple, like nextval). Arity 2 →
  // isCalled defaults true; arity 3 → the boolean third argument.
  if (e.func === "setval") {
    m.charge(COSTS.sequenceAdvance);
    const seqName = parseNameText((vals[0] as { text: string }).text);
    const isCalled = vals.length > 2 ? (vals[2] as { value: boolean }).value : true;
    return intValue(env.exec.seqSetval(seqName, (vals[1] as { int: bigint }).int, isCalled));
  }
  if (e.func === "lastval") {
    return intValue(env.exec.seqLastval());
  }
  // json/jsonb processing functions (B1, json-sql-functions.md §2). A jsonb arg is the node
  // directly; a json arg is parsed from its verbatim text on demand (json.md §4), then dispatched
  // to the same kernel. The NULL-input case was already handled by the blanket propagation above.
  if (e.func === "jsonb_typeof" || e.func === "json_typeof") {
    // Neither reads string contents, so a json arg is only lexed (jsonArgShape, json.md §4.2).
    return textValue(jsonTypeofName(jsonArgShape(vals[0]!)));
  }
  if (e.func === "jsonb_array_length" || e.func === "json_array_length") {
    return intValue(jsonArrayLength(jsonArgShape(vals[0]!)));
  }
  if (e.func === "jsonb_strip_nulls") {
    return jsonbValue(jsonStripNulls(jsonArgNode(vals[0]!)));
  }
  if (e.func === "json_strip_nulls") {
    // json_strip_nulls returns json — render the stripped tree COMPACTLY (PG's json output
    // style), preserving the on-demand parse's key order.
    return jsonValue(jsonCompactOut(jsonStripNulls(jsonArgNode(vals[0]!))));
  }
  if (e.func === "jsonb_pretty") {
    return textValue(jsonbPrettyText(vals[0]!, m));
  }
  if (e.func === "json_serialize") {
    // JSON_SERIALIZE(v) → the value's text serialization: a json value verbatim, a jsonb value its
    // canonical (jsonbOut) render (json-sql-functions.md §5). STRICT (NULL handled above).
    const v0 = vals[0]!;
    if (v0.kind === "json") return growthResult(m, e.args, textValue(v0.text));
    if (v0.kind === "jsonb") return growthResult(m, e.args, textValue(jsonbOut(v0.node)));
    throw new Error("BUG: resolver restricts JSON_SERIALIZE to json/jsonb");
  }
  if (e.func === "length") {
    // length(text) → i32 — the number of characters (Unicode code points). TS strings are
    // UTF-16, so codePointCount counts code points, NOT s.length, which would over-count
    // astral characters as surrogate pairs (string-functions.md §2/§3).
    // Over bytea, length is the byte count (string-functions.md §4).
    const v0 = vals[0]!;
    if (isByteaValue(v0)) return intValue(BigInt(v0.body.length));
    const s = (v0 as { text: string }).text;
    // Each space removed by bpchar trimming is one code unit and one
    // scalar. The charge uses the original width, including padding.
    const trimmed = v0.kind === "bpchar" ? bpcharTrim(s) : s;
    const count = codePointCount(trimmed);
    m.charge(characterCost(utf8ByteLength(s), count + (s.length - trimmed.length)));
    return intValue(BigInt(count));
  }
  if (e.func === "octet_length") {
    // octet_length(text) → i32 — the UTF-8 byte count, distinct from length's code-point
    // count (string-functions.md §3). utf8ByteLength measures without encoding. Over bytea, the
    // byte count (§4).
    const v0 = vals[0]!;
    if (isByteaValue(v0)) return intValue(BigInt(v0.body.length));
    return intValue(BigInt(utf8ByteLength((v0 as { text: string }).text)));
  }
  if (e.func === "bit_length") {
    // bit_length(text) → i32 — the UTF-8 bit count = byte count × 8. Over bytea, bytes × 8.
    const v0 = vals[0]!;
    if (isByteaValue(v0)) return intValue(BigInt(v0.body.length * 8));
    return intValue(BigInt(utf8ByteLength((v0 as { text: string }).text) * 8));
  }
  if (e.func === "substr") {
    // substr / substring(text, start[, count]) → text — the function form of SUBSTRING; over
    // bytea the same window over bytes (string-functions.md §4).
    const start = (vals[1] as { int: bigint }).int;
    const count = vals.length > 2 ? (vals[2] as { int: bigint }).int : null;
    const v0 = vals[0]!;
    if (isByteaValue(v0)) return byteaValue(substrBytes(v0.body, start, count));
    return textValue(substrChars((v0 as { text: string }).text, start, count));
  }
  if (e.func === "left") {
    // left(text, n) → text — the first n characters (negative n drops the last |n|).
    const s = (vals[0] as { text: string }).text;
    return textValue(leftChars(s, (vals[1] as { int: bigint }).int));
  }
  if (e.func === "right") {
    // right(text, n) → text — the last n characters (negative n drops the first |n|).
    const s = (vals[0] as { text: string }).text;
    return textValue(rightChars(s, (vals[1] as { int: bigint }).int));
  }
  if (e.func === "lpad") {
    // lpad(text, length[, fill]) → text — pad/truncate on the LEFT (default fill a space).
    const s = (vals[0] as { text: string }).text;
    const length = (vals[1] as { int: bigint }).int;
    const fill = vals.length > 2 ? (vals[2] as { text: string }).text : " ";
    return textValue(padChars(s, length, fill, true, m));
  }
  if (e.func === "rpad") {
    // rpad(text, length[, fill]) → text — pad/truncate on the RIGHT (default fill a space).
    const s = (vals[0] as { text: string }).text;
    const length = (vals[1] as { int: bigint }).int;
    const fill = vals.length > 2 ? (vals[2] as { text: string }).text : " ";
    return textValue(padChars(s, length, fill, false, m));
  }
  if (e.func === "btrim") {
    // btrim(text[, chars]) → text — trim `chars`-set characters from both ends.
    if (isByteaValue(vals[0]!)) {
      // btrim(bytea, bytes) → bytea — the same trim over a byte set (§4).
      const set = (vals[1] as { body: Uint8Array }).body;
      return byteaValue(trimBytes(vals[0]!.body, set, true, true));
    }
    const s = (vals[0] as { text: string }).text;
    const set = vals.length > 1 ? (vals[1] as { text: string }).text : " ";
    return textValue(trimChars(s, set, true, true));
  }
  if (e.func === "ltrim") {
    // ltrim(text[, chars]) → text — trim `chars`-set characters from the LEFT end.
    if (isByteaValue(vals[0]!)) {
      // ltrim(bytea, bytes) → bytea — the same trim over a byte set (§4).
      const set = (vals[1] as { body: Uint8Array }).body;
      return byteaValue(trimBytes(vals[0]!.body, set, true, false));
    }
    const s = (vals[0] as { text: string }).text;
    const set = vals.length > 1 ? (vals[1] as { text: string }).text : " ";
    return textValue(trimChars(s, set, true, false));
  }
  if (e.func === "rtrim") {
    // rtrim(text[, chars]) → text — trim `chars`-set characters from the RIGHT end.
    if (isByteaValue(vals[0]!)) {
      // rtrim(bytea, bytes) → bytea — the same trim over a byte set (§4).
      const set = (vals[1] as { body: Uint8Array }).body;
      return byteaValue(trimBytes(vals[0]!.body, set, false, true));
    }
    const s = (vals[0] as { text: string }).text;
    const set = vals.length > 1 ? (vals[1] as { text: string }).text : " ";
    return textValue(trimChars(s, set, false, true));
  }
  if (e.func === "replace") {
    // replace(text, from, to) → text — substring replace-all; empty `from` is a no-op.
    const s = (vals[0] as { text: string }).text;
    const from = (vals[1] as { text: string }).text;
    const to = (vals[2] as { text: string }).text;
    return textValue(replaceText(s, from, to, m));
  }
  if (e.func === "translate") {
    // translate(text, from, to) → text — per-character map/delete.
    const s = (vals[0] as { text: string }).text;
    const from = (vals[1] as { text: string }).text;
    const to = (vals[2] as { text: string }).text;
    return textValue(translateChars(s, from, to));
  }
  if (e.func === "repeat") {
    // repeat(text, n) → text — concatenate the string n times.
    const s = (vals[0] as { text: string }).text;
    return textValue(repeatText(s, (vals[1] as { int: bigint }).int, m));
  }
  if (e.func === "reverse") {
    // reverse(text) → text — the code points in reverse order. [...s] splits by code point
    // (not UTF-16 unit), so an astral character stays intact (string-functions.md §2).
    const s = (vals[0] as { text: string }).text;
    return textValue([...s].reverse().join(""));
  }
  if (e.func === "strpos") {
    // strpos(text, substring) → i32 — 1-based code-point position, else 0. indexOf gives a
    // UTF-16-unit offset; the match begins at a code-point boundary, so the code-point
    // position is the code-point count of the prefix + 1 (empty sub → 1, string-functions.md §3).
    if (isByteaValue(vals[0]!)) {
      // position(bytea, sub) → i32 — the 1-based byte position (§4).
      return intValue(positionBytes(vals[0]!.body, (vals[1] as { body: Uint8Array }).body));
    }
    const s = (vals[0] as { text: string }).text;
    const sub = (vals[1] as { text: string }).text;
    const idx = s.indexOf(sub);
    return intValue(idx < 0 ? 0n : BigInt([...s.slice(0, idx)].length + 1));
  }
  if (e.func === "split_part") {
    // split_part(text, delimiter, n) → text — the n-th split field.
    const s = (vals[0] as { text: string }).text;
    const delim = (vals[1] as { text: string }).text;
    return textValue(splitPart(s, delim, (vals[2] as { int: bigint }).int));
  }
  if (e.func === "starts_with") {
    // starts_with(text, prefix) → boolean — string begins with prefix.
    const s = (vals[0] as { text: string }).text;
    const pfx = (vals[1] as { text: string }).text;
    return boolValue(s.startsWith(pfx));
  }
  if (e.func === "ascii") {
    // ascii(text) → i32 — the code point of the first character (empty → 0). codePointAt(0)
    // returns the full code point (an astral char is one value, not a surrogate, §2).
    const s = (vals[0] as { text: string }).text;
    return intValue(BigInt(s.length === 0 ? 0 : (s.codePointAt(0) ?? 0)));
  }
  if (e.func === "chr") {
    // chr(int) → text — the one-character string for a code point.
    return textValue(chrText((vals[0] as { int: bigint }).int));
  }
  if (e.func === "initcap") {
    // initcap(text) → text — titlecase each word.
    return textValue(initcapAscii((vals[0] as { text: string }).text));
  }
  if (e.func === "to_hex") {
    // to_hex(int) → text — lowercase hex of the 64-bit two's-complement pattern. asUintN(64)
    // maps a negative i64 to its unsigned bit pattern, matching Rust/Go.
    const n = (vals[0] as { int: bigint }).int;
    return textValue(BigInt.asUintN(64, n).toString(16));
  }
  if (e.func === "encode") {
    // encode(bytea, format) → text — hex / base64 / escape.
    const bytes = (vals[0] as { body: Uint8Array }).body;
    const fmt = (vals[1] as { text: string }).text;
    // A growth kernel: hex doubles its input (cost.md §8.1).
    return growthResult(m, e.args, textValue(encodeBytea(bytes, fmt)));
  }
  if (e.func === "decode") {
    // decode(text, format) → bytea — parse hex / base64 / escape back to bytes.
    const s = (vals[0] as { text: string }).text;
    const fmt = (vals[1] as { text: string }).text;
    return byteaValue(decodeText(s, fmt));
  }
  if (e.func === "get_byte") {
    // get_byte(bytea, n) → i32 — the n-th byte (0-based), unsigned.
    const bytes = (vals[0] as { body: Uint8Array }).body;
    return intValue(getByte(bytes, (vals[1] as { int: bigint }).int));
  }
  if (e.func === "set_byte") {
    // set_byte(bytea, n, v) → bytea — the n-th byte replaced by v's low 8 bits.
    const bytes = (vals[0] as { body: Uint8Array }).body;
    const n = (vals[1] as { int: bigint }).int;
    return byteaValue(setByte(bytes, n, (vals[2] as { int: bigint }).int));
  }
  if (e.func === "get_bit") {
    // get_bit(bytea, n) → i32 — the n-th bit (0-based), 0 or 1.
    const bytes = (vals[0] as { body: Uint8Array }).body;
    return intValue(getBit(bytes, (vals[1] as { int: bigint }).int));
  }
  if (e.func === "set_bit") {
    // set_bit(bytea, n, v) → bytea — the n-th bit set to v (0 or 1).
    const bytes = (vals[0] as { body: Uint8Array }).body;
    const n = (vals[1] as { int: bigint }).int;
    return byteaValue(setBit(bytes, n, (vals[2] as { int: bigint }).int));
  }
  if (e.func === "to_char") {
    // to_char(x, template) → text (formatting.md §3, §6), the kernel picked by the operand. A growth
    // kernel: the output is a bounded multiple of the template (cost.md §8.1). A timestamptz is
    // decomposed in the session zone (one timezone unit). An empty datetime template is NULL.
    const v = vals[0]!;
    const tmpl = (vals[1] as { text: string }).text;
    let out: string | null;
    if (v.kind === "timestamp") out = toCharTimestamp(v.micros, tmpl);
    else if (v.kind === "timestamptz") {
      out = toCharTimestamptz(v.micros, env.exec.session.timeZone, tmpl, m);
    } else if (v.kind === "interval") out = toCharInterval(v.iv, tmpl);
    else if (v.kind === "int") out = toCharInt(v.int, e.argWidth === "i64", tmpl);
    else if (v.kind === "decimal") out = toCharDecimal(v.dec, tmpl);
    else if (v.kind === "f32" || v.kind === "f64") {
      out = toCharFloat(v.value, v.kind === "f32", tmpl);
    } else throw new Error("unreachable: resolver restricts to_char's operand");
    return growthResult(m, e.args, out === null ? nullValue() : textValue(out));
  }
  if (e.func === "to_timestamp") {
    // to_timestamp(text, template) → timestamptz (formatting.md §5): an offset-less reading is
    // interpreted in the session zone (one timezone unit). to_timestamp(f64) reads Unix seconds.
    const v = vals[0]!;
    if (v.kind === "f32" || v.kind === "f64") return timestamptzValue(toTimestampFloat(v.value));
    const input = (v as { text: string }).text;
    const tmpl = (vals[1] as { text: string }).text;
    return timestamptzValue(toTimestampText(input, tmpl, env.exec.session.timeZone, m));
  }
  if (e.func === "to_date") {
    const input = (vals[0] as { text: string }).text;
    return dateValue(toDateText(input, (vals[1] as { text: string }).text));
  }
  if (e.func === "to_number") {
    const input = (vals[0] as { text: string }).text;
    const d = toNumberText(input, (vals[1] as { text: string }).text, m);
    return d === null ? nullValue() : decimalValue(d);
  }
  if (e.func === "md5") {
    // md5(text | bytea) → text — 32 lowercase hex digits; text hashes its UTF-8 bytes.
    const v = vals[0]!;
    return textValue(md5Hex(isByteaValue(v) ? v.body : (v as { text: string }).text));
  }
  if (e.func === "sha224" || e.func === "sha256" || e.func === "sha384" || e.func === "sha512") {
    // sha224/sha256/sha384/sha512(bytea) → bytea — the raw SHA-2 digest.
    return byteaValue(sha2Digest(e.func, (vals[0] as { body: Uint8Array }).body));
  }
  if (e.func === "overlay") {
    // overlay(string, new, start[, count]) → text / bytea — the SQL OVERLAY splice; count
    // defaults to length(new) (characters for text, bytes for bytea). A growth kernel (cost.md
    // §8.1), free over constant operands.
    const start = (vals[2] as { int: bigint }).int;
    const v0 = vals[0]!;
    const v1 = vals[1]!;
    if (isByteaValue(v0) && isByteaValue(v1)) {
      const count = vals.length > 3 ? (vals[3] as { int: bigint }).int : BigInt(v1.body.length);
      return growthResult(m, e.args, byteaValue(overlayBytes(v0.body, v1.body, start, count)));
    }
    const s = (v0 as { text: string }).text;
    const r = (v1 as { text: string }).text;
    const count = vals.length > 3 ? (vals[3] as { int: bigint }).int : BigInt(codePointCount(r));
    return growthResult(m, e.args, textValue(overlayChars(s, r, start, count)));
  }
  if (e.func === "bytea_concat") {
    // bytea || bytea → bytea. A growth kernel (cost.md §8.1), free over constant operands.
    const a = (vals[0] as { body: Uint8Array }).body;
    const b = (vals[1] as { body: Uint8Array }).body;
    const out = new Uint8Array(a.length + b.length);
    out.set(a, 0);
    out.set(b, a.length);
    return growthResult(m, e.args, byteaValue(out));
  }
  if (e.func === "text_concat") {
    // text || text → text. A growth kernel (cost.md §8.1), free over constant operands.
    const a = (vals[0] as { text: string }).text;
    const b = (vals[1] as { text: string }).text;
    return growthResult(m, e.args, textValue(a + b));
  }
  if (e.func === "quote_literal") {
    // quote_literal(text) → text — wrap as a SQL string literal. A growth kernel: quoting
    // doubles every quote (cost.md §8.1).
    return growthResult(m, e.args, textValue(quoteLiteralText((vals[0] as { text: string }).text)));
  }
  if (e.func === "similar_to_escape") {
    // similar_to_escape(pattern [, escape]) → text — the SIMILAR TO translation (regex.md §8f.1), a
    // growth kernel like like_escape.
    const out = similarToEscape(
      (vals[0] as { text: string }).text,
      vals.length > 1 ? (vals[1] as { text: string }).text : undefined,
    );
    return growthResult(m, e.args, textValue(out));
  }
  if (e.func === "like_escape") {
    // like_escape(pattern, escape) → text — the LIKE … ESCAPE rewrite (grammar.md §22). A growth
    // kernel like quote_literal: it can double backslashes, and nests.
    const out = likeEscapeText(
      (vals[0] as { text: string }).text,
      (vals[1] as { text: string }).text,
    );
    return growthResult(m, e.args, textValue(out));
  }
  if (e.func === "quote_ident") {
    // quote_ident(text) → text — wrap as a SQL identifier; a growth kernel like quote_literal.
    return growthResult(m, e.args, textValue(quoteIdentText((vals[0] as { text: string }).text)));
  }
  if (e.func === "pi") {
    // pi() — the constant π, no operand (float.md §8). In-contract: Math.PI is the same f64
    // literal in every core.
    return float64Value(Math.PI);
  }
  if (e.func === "div") {
    // div(a, b): the truncated integer quotient at scale 0, computed EXACTLY as (a − a%b)/b —
    // a − a%b is exactly q·b, so the division is exact and roundToScale(0) only drops the
    // (already-zero) fraction. rem() traps 22012 on a zero divisor. Integer operands promote.
    const toDec = (v: Value): Decimal =>
      v.kind === "int" ? Decimal.fromBigInt(v.int) : (v as { dec: Decimal }).dec;
    const a = toDec(vals[0]!);
    const b = toDec(vals[1]!);
    const q = a.sub(a.rem(b)).div(b);
    return decimalValue(q.roundToScale(0));
  }
  if (e.func === "gcd") {
    // gcd: integer operands → Euclid over bigint (the result must fit the promoted type, else
    // 22003 — gcd(MinInt64, 0) and the rare i16-cap edge); a decimal operand → exact decimal
    // Euclid at scale max(sₐ, s_b). gcd(0, 0) = 0.
    const a0 = vals[0]!;
    const b0 = vals[1]!;
    if (a0.kind === "int" && b0.kind === "int") {
      const g = gcdBigint(a0.int, b0.int);
      if (!inRange(e.result!, g)) throw overflow(e.result!);
      return intValue(g);
    }
    const toDec = (v: Value): Decimal =>
      v.kind === "int" ? Decimal.fromBigInt(v.int) : (v as { dec: Decimal }).dec;
    return decimalValue(gcdDecimalValue(toDec(a0), toDec(b0)));
  }
  if (e.func === "lcm") {
    // lcm: |a/gcd·b|. Integer → the promoted type (an out-of-range magnitude → 22003); a
    // decimal operand → exact at scale max(sₐ, s_b). lcm(_, 0) = 0.
    const a0 = vals[0]!;
    const b0 = vals[1]!;
    if (a0.kind === "int" && b0.kind === "int") {
      const l = lcmBigint(a0.int, b0.int);
      if (!inRange(e.result!, l)) throw overflow(e.result!);
      return intValue(l);
    }
    const toDec = (v: Value): Decimal =>
      v.kind === "int" ? Decimal.fromBigInt(v.int) : (v as { dec: Decimal }).dec;
    return decimalValue(lcmDecimalValue(toDec(a0), toDec(b0)));
  }
  if (e.func === "factorial") {
    // factorial(n) = n! at scale 0. A negative operand → 22003. Each multiply is metered
    // (size-scaled decimal_work, guarded) so the cost ceiling bounds a large factorial before
    // its limb work runs (cost.md §3, §13); a product over the value cap traps 22003.
    const n = (vals[0] as { int: bigint }).int;
    if (n < 0n)
      throw engineError(
        "numeric_value_out_of_range",
        "factorial of a negative number is undefined",
      );
    let acc = Decimal.fromBigInt(1n);
    for (let k = 2n; k <= n; k++) {
      const kd = Decimal.fromBigInt(k);
      m.charge(decimalWorkCost(workMul(acc, kd) - 1));
      m.guard();
      acc = acc.mul(kd);
    }
    return decimalValue(acc);
  }
  if (e.func === "width_bucket") {
    // width_bucket(op, low, high, count): the histogram bucket index. count > 0 (else 2201G);
    // dispatch numeric vs float on the operand; the raw index is range-checked to int4.
    const count = (vals[3] as { int: bigint }).int;
    if (count <= 0n) throw widthBucketErr("count must be greater than zero");
    const op = vals[0]!;
    // The resolver guarantees the value trio is homogeneous: all float → the float kernel;
    // otherwise the numeric kernel (integers promote to decimal).
    const fv = (v: Value): number => (v as { value: number }).value;
    const toDec = (v: Value): Decimal =>
      v.kind === "int" ? Decimal.fromBigInt(v.int) : (v as { dec: Decimal }).dec;
    const idx =
      op.kind === "f32" || op.kind === "f64"
        ? widthBucketFloat(fv(op), fv(vals[1]!), fv(vals[2]!), count)
        : widthBucketNumeric(toDec(op), toDec(vals[1]!), toDec(vals[2]!), count);
    if (!inRange("i32", idx)) throw overflow("i32");
    return intValue(idx);
  }
  if (e.func === "scale") {
    // scale(numeric) → the display (fractional-digit) scale, as i32 (always ≤ 16383). An integer
    // coerced to the decimal overload has scale 0 (arg-coercion.md §4).
    const v = vals[0]!;
    if (v.kind === "int") return intValue(0n);
    return intValue(BigInt((v as { dec: Decimal }).dec.scale));
  }
  if (e.func === "min_scale") {
    // min_scale(numeric) → the smallest exact scale (trailing fractional zeros dropped).
    const v = vals[0]!;
    if (v.kind === "int") return intValue(0n);
    return intValue(BigInt(minScaleOf((v as { dec: Decimal }).dec)));
  }
  if (e.func === "trim_scale") {
    // trim_scale(numeric) → the value re-scaled down to its min_scale (exact; the dropped
    // digits are zeros, so roundToScale does not round). A coerced integer is already scale 0.
    const v = vals[0]!;
    if (v.kind === "int") return decimalValue(Decimal.fromBigInt(v.int));
    const d = (v as { dec: Decimal }).dec;
    return decimalValue(d.roundToScale(minScaleOf(d)));
  }
  const v0 = vals[0];
  // Float scalar functions (float.md §8): dispatch on the operand being a float value. Per the
  // catalog, only abs is operand-typed (result "promoted"); every other float func returns
  // f64 (result "f64") — so the result Value's width is e.result, not argWidth. The
  // computation is done in binary64; abs frounds for a f32 result via e.result.
  if (v0.kind === "f32" || v0.kind === "f64") {
    if (e.func === "pow") {
      // pow(x, y): both operands are float (promoted to one width at resolve); result f64.
      const v1 = vals[1] as { value: number };
      return evalFloatPow(v0.value, v1.value, e.result!);
    }
    if (e.func === "atan2") {
      // atan2(y, x): y is vals[0], x is vals[1] (both widened to f64). Quadrant-aware; no trap.
      const v1 = vals[1] as { value: number };
      return float64Value(Math.atan2(v0.value, v1.value));
    }
    // round(x, n): n is an int operand; the unary funcs ignore it.
    const places = vals.length > 1 ? Number((vals[1] as { int: bigint }).int) : 0;
    return evalFloatFunc(e.func, v0.value, places, e.result!);
  }
  if (isBitwiseFunc(e.func)) {
    // A host operand or result is an integer engine kernel's, as for abs below.
    const b = vals.length === 2 ? (vals[1] as { int: bigint }).int : 0n;
    const n = evalBitwise(e.func, (v0 as { int: bigint }).int, b, e.result!);
    return (e.kreg?.hostResult ?? null) !== null ? kernelHostInt(e.kreg!, n) : intValue(n);
  }
  if (e.func === "abs") {
    if (v0.kind === "int" || v0.kind === "host") {
      // abs over an integer: |x| then range-check at the result type's boundary
      // (abs(i16 -32768) → 22003), exactly like neg. A host operand is an integer engine kernel's
      // over a host type of its class (engine_kernel.ts).
      let n = v0.int!;
      if (n < 0n) n = -n;
      const hostResult = e.kreg?.hostResult ?? null;
      if (hostResult !== null) {
        if (!inRange(e.result!, n)) throw hostResult.outOfRange();
        return kernelHostInt(e.kreg!, n);
      }
      if (!inRange(e.result!, n)) throw overflow(e.result!);
      return intValue(n);
    }
    return decimalValue((v0 as { dec: Decimal }).dec.abs());
  }
  if (e.func === "sign") {
    // sign over a decimal → numeric at scale 0 (-1 / 0 / +1). An integer coerced to the decimal
    // overload (arg-coercion.md §4) converts at scale 0.
    const d = v0.kind === "int" ? Decimal.fromBigInt(v0.int) : (v0 as { dec: Decimal }).dec;
    const s = d.limbs.length === 0 ? 0n : d.neg ? -1n : 1n;
    return decimalValue(Decimal.fromBigInt(s));
  }
  if (e.func === "ceil" || e.func === "floor" || e.func === "trunc") {
    // ceil/ceiling/floor/trunc over decimal (and integer, promoted) — the EXACT-numeric
    // overloads (decimal.md §6, functions.md §9). The float overloads returned above. ceil/
    // floor round to scale 0 toward ±∞ (a round-up carry can trap 22003); trunc truncates
    // toward zero to scale 0 or its n-place argument (never overflows).
    const dd = v0.kind === "int" ? Decimal.fromBigInt(v0.int) : (v0 as { dec: Decimal }).dec;
    if (e.func === "ceil") return decimalValue(dd.ceil());
    if (e.func === "floor") return decimalValue(dd.floor());
    const places = vals.length > 1 ? Number((vals[1] as { int: bigint }).int) : 0;
    return decimalValue(dd.truncPlaces(places));
  }
  if (
    e.func === "sqrt" ||
    e.func === "exp" ||
    e.func === "ln" ||
    e.func === "log10" ||
    e.func === "log" ||
    e.func === "pow"
  ) {
    // EXACT-numeric transcendentals over decimal (decimal.md §8). Float operands returned
    // above; here the operand is decimal — a PG-faithful arbitrary-precision kernel,
    // byte-identical across cores. Domain errors: sqrt of a negative and the power domain
    // errors → 2201F; ln/log of a non-positive → 2201E; exp/power overflow → 22003. An integer
    // argument coerced to the decimal overload converts at scale 0 (arg-coercion.md §4).
    const toDec = (v: Value): Decimal =>
      v.kind === "int" ? Decimal.fromBigInt(v.int) : (v as { dec: Decimal }).dec;
    const a = toDec(v0);
    switch (e.func) {
      case "sqrt":
        return decimalValue(a.decSqrt(m));
      case "exp":
        return decimalValue(a.decExp(m));
      case "ln":
        return decimalValue(a.decLn(m));
      case "log10":
        return decimalValue(a.decLog10(m));
      case "log": {
        const num = vals.length > 1 ? toDec(vals[1]!) : null;
        return decimalValue(num ? Decimal.decLog(a, num, m) : a.decLog10(m));
      }
      default: {
        // pow (the catalog `power(decimal,decimal)`, renamed to "pow" at resolve)
        const exp = toDec(vals[1]!);
        return decimalValue(Decimal.decPower(a, exp, m));
      }
    }
  }
  // round
  const d = v0.kind === "int" ? Decimal.fromBigInt(v0.int) : (v0 as { dec: Decimal }).dec;
  const places = vals.length > 1 ? Number((vals[1] as { int: bigint }).int) : 0;
  return decimalValue(d.roundPlaces(places));
}

function evalArrayFuncNode(
  e: Of<"arrayFunc">,
  row: Row,
  env: EvalEnv,
  m: Meter,
): EvalResult<Value> {
  // A polymorphic array function (spec/design/array-functions.md §3). One operator_eval per call;
  // arguments charge their own. NULL handling is per-kernel (the introspectors propagate, the
  // builders are non-strict), so — unlike "scalarFunc" — there is no blanket NULL short-circuit.
  m.charge(COSTS.operatorEval);
  return evalCallOperands(e, e.args, row, env, m, applyArrayFunc);
}

function applyArrayFunc(e: Of<"arrayFunc">, vals: Value[], env: EvalEnv, m: Meter): Value {
  // array_to_string renders its elements in the session zone (an amplifier that charges itself,
  // cost.md §8.1).
  if (e.func === "array_to_string") return arrayToStringValue(vals, env.exec.session.timeZone, m);
  const out = evalArrayFunc(e.func, vals, m);
  // The builders are growth kernels (cost.md §8.1), free over constant operands.
  if (
    (e.func === "array_append" || e.func === "array_prepend" || e.func === "array_cat") &&
    !e.args.every(rexprIsConstant)
  )
    chargeOutput(m, out);
  return out;
}

function evalRangeFuncNode(
  e: Of<"rangeFunc">,
  row: Row,
  env: EvalEnv,
  m: Meter,
): EvalResult<Value> {
  // A polymorphic range accessor (spec/design/range-functions.md §1, RF1). One operator_eval per
  // call; arguments charge their own. STRICT (a NULL range → NULL), handled in the kernel.
  m.charge(COSTS.operatorEval);
  return evalCallOperands(e, e.args, row, env, m, applyRangeFunc);
}

function applyRangeFunc(e: Of<"rangeFunc">, vals: Value[], _env: EvalEnv, _m: Meter): Value {
  return evalRangeFunc(e.func, vals);
}

function* evalRangeCtorNodeSteps(
  e: Of<"rangeCtor">,
  row: Row,
  env: EvalEnv,
  m: Meter,
): Steps<Value> {
  // A range CONSTRUCTOR call (spec/design/range-functions.md §2, RF2). One operator_eval (like
  // the range accessors); arguments charge their own evaluation. Non-strict — the kernel turns a
  // NULL bound into an infinite bound, so there is no blanket NULL short-circuit.
  m.charge(COSTS.operatorEval);
  const vals: Value[] = [];
  for (const a of e.args) vals.push(yield* evalExprSteps(a, row, env, m));
  return evalRangeCtor(e.elem, vals, env.exec.inputZone());
}

function* evalRangeOpNodeSteps(e: Of<"rangeOp">, row: Row, env: EvalEnv, m: Meter): Steps<Value> {
  // A range BOOLEAN operator (spec/design/range-functions.md §3, RF3). One operator_eval; the
  // operands charge their own evaluation. STRICT — a NULL operand short-circuits to NULL in
  // evalRangeOp.
  m.charge(COSTS.operatorEval);
  const l = yield* evalExprSteps(e.args[0]!, row, env, m);
  const r = yield* evalExprSteps(e.args[1]!, row, env, m);
  return evalRangeOp(e.op, l, r, e.elem, env.exec.inputZone());
}

function* evalRangeSetOpNodeSteps(
  e: Of<"rangeSetOp">,
  row: Row,
  env: EvalEnv,
  m: Meter,
): Steps<Value> {
  // A range SET operator (spec/design/range-functions.md §4). One operator_eval; the operands
  // charge their own evaluation. STRICT — a NULL operand short-circuits to NULL in evalRangeSetOp.
  m.charge(COSTS.operatorEval);
  const l = yield* evalExprSteps(e.args[0]!, row, env, m);
  const r = yield* evalExprSteps(e.args[1]!, row, env, m);
  return evalRangeSetOp(e.op, l, r);
}

function* evalVariadicNodeSteps(e: Of<"variadic">, row: Row, env: EvalEnv, m: Meter): Steps<Value> {
  // A VARIADIC argument-counting call (spec/design/array-functions.md §12). One operator_eval
  // (the per-element/arg count walk is unmetered, like the array introspectors §3.3); arguments
  // charge their own. Non-strict — no blanket NULL short-circuit. The two forms differ: the
  // spread form counts the args' null-ness (never NULL); the VARIADIC-array form returns NULL on
  // a NULL whole-array, else counts the array's flattened elements' null-ness.
  m.charge(COSTS.operatorEval);
  if (e.func === "concat" || e.func === "concat_ws" || e.func === "format") {
    // The text builders (string-functions.md §6): non-strict, so every argument is evaluated first.
    const vals: Value[] = [];
    for (const a of e.args) vals.push(yield* evalExprSteps(a, row, env, m));
    return textVariadic(e.func, e.args, vals, e.arrayForm, env.exec.session.timeZone, m);
  }
  const wantNulls = e.func === "num_nulls";
  if (e.arrayForm) {
    const v = yield* evalExprSteps(e.args[0]!, row, env, m);
    if (v.kind === "null") return nullValue();
    if (v.kind !== "array") throw new Error("resolver restricts a VARIADIC operand to an array");
    return intValue(BigInt(countNulls(v.elements, wantNulls)));
  }
  const vals: Value[] = [];
  for (const a of e.args) vals.push(yield* evalExprSteps(a, row, env, m));
  return intValue(BigInt(countNulls(vals, wantNulls)));
}

function* evalJsonBuildNodeSteps(
  e: Of<"jsonBuild">,
  row: Row,
  env: EvalEnv,
  m: Meter,
): Steps<Value> {
  // A VARIADIC json/jsonb builder (json-sql-functions.md §2). Gather the argument values (the
  // spread form directly; the VARIADIC-array form spreads the lone array — a NULL whole-array →
  // SQL NULL), then build an array / object node. Non-strict — a NULL argument is JSON null
  // (array) or a value (object), so no blanket NULL short-circuit.
  m.charge(COSTS.operatorEval);
  let vals: Value[];
  if (e.arrayForm) {
    const v = yield* evalExprSteps(e.args[0]!, row, env, m);
    if (v.kind === "null") return nullValue();
    if (v.kind !== "array") throw new Error("resolver restricts a VARIADIC operand to an array");
    vals = v.elements;
  } else {
    vals = [];
    for (const a of e.args) vals.push(yield* evalExprSteps(a, row, env, m));
  }
  m.charge(COSTS.operatorEval * BigInt(vals.length));
  // A finite timestamptz at any depth renders in the session zone: one timezone unit each,
  // charged before rendering (json-sql-functions.md §2.2).
  let zoned = 0;
  for (const v of vals) zoned += zoneRenderCount(v);
  m.charge(COSTS.timezone * BigInt(zoned));
  m.guard();
  // Each argument's static type: the spread form's own, the VARIADIC-array form's element.
  const elemType = (i: number): ResolvedType => {
    if (!e.arrayForm) return e.types[i]!;
    const t = e.types[0]!;
    if (t.kind !== "array") throw new Error("a VARIADIC operand is an array");
    return t.elem;
  };
  const zone = env.exec.session.timeZone;
  if (e.buildKind === "array") {
    if (e.json) {
      // json_build_array → a `json` value: each element's json image, joined `, ` inside `[...]`.
      const out: string[] = ["["];
      vals.forEach((v, i) => {
        if (i > 0) out.push(", ");
        datumToJson(v, elemType(i), zone, out);
      });
      out.push("]");
      // The builders nest their arguments one level (json.md §6.4).
      const text = out.join("");
      jsonCheckTextDepth(text);
      return growthResult(m, e.args, jsonValue(text));
    }
    // jsonb_build_array → a jsonb value: each argument's jsonb image, canonical render.
    const out: JsonNode = {
      kind: "array",
      elements: vals.map((v, i) => datumToJsonb(v, elemType(i), zone)),
    };
    jsonCheckDepth(out);
    return growthResult(m, e.args, jsonbValue(out));
  }
  // object
  if (vals.length % 2 !== 0) {
    throw engineError("invalid_parameter_value", "argument list must have even number of elements");
  }
  if (e.json) {
    // json_build_object → a `json` value keeping argument order + duplicate keys: the key as a
    // JSON string, `" : "` (space-colon-space) before the value's json image, members joined `, `
    // inside `{...}`. A NULL key is 22004 (the jsonb form's is 22023).
    const out: string[] = ["{"];
    for (let i = 0; i < vals.length; i += 2) {
      if (vals[i]!.kind === "null") throw objectKeyNull();
      if (i > 0) out.push(", ");
      writeJsonString(jsonKeyText(vals[i]!, zone), out);
      out.push(" : ");
      datumToJson(vals[i + 1]!, elemType(i + 1), zone, out);
    }
    out.push("}");
    const text = out.join("");
    jsonCheckTextDepth(text);
    return growthResult(m, e.args, jsonValue(text));
  }
  // jsonb_build_object → a jsonb object: (key, jsonb image) members, last-wins dedup + canonical
  // key sort via makeObject.
  const members: JsonMember[] = [];
  for (let i = 0; i < vals.length; i += 2) {
    if (vals[i]!.kind === "null") {
      throw engineError("invalid_parameter_value", `argument ${i + 1}: key must not be null`);
    }
    const key = jsonKeyText(vals[i]!, zone);
    members.push({ key, value: datumToJsonb(vals[i + 1]!, elemType(i + 1), zone) });
  }
  const out = jsonMakeObject(members);
  jsonCheckDepth(out);
  return growthResult(m, e.args, jsonbValue(out));
}

function* evalJsonSetInsertNodeSteps(
  e: Of<"jsonSetInsert">,
  row: Row,
  env: EvalEnv,
  m: Meter,
): Steps<Value> {
  // jsonb_set / jsonb_insert (json-sql-functions.md §2): STRICT path mutation. Any NULL argument
  // → SQL NULL (a NULL path element is the kernel's 22004). jsonb_set_lax is jsonb_set that is
  // not strict in the value: a SQL NULL value is handled by its null_value_treatment.
  m.charge(COSTS.operatorEval);
  const vals = yield* evalExpressionsSteps(e.args, row, env, m);
  m.guard();
  const [target, pathV, valueV, flagV] = vals as [Value, Value, Value, Value];
  let valueNode: JsonNode;
  if (e.lax) {
    if (target.kind === "null" || pathV.kind === "null" || flagV.kind === "null") {
      return nullValue();
    }
    const treatmentV = vals[4]!;
    // An explicit NULL treatment is rejected even for a non-NULL value (PG).
    if (treatmentV.kind !== "text") throw jsonBadNullValueTreatment();
    if (valueV.kind === "null") {
      switch (treatmentV.text) {
        case "raise_exception":
          throw jsonNullValueRaised();
        case "use_json_null":
          valueNode = { kind: "null" };
          break;
        case "delete_key": {
          // `#-` (jsonb_delete_path): removing a member never grows the document, so no
          // output charge and no depth check.
          const path = jsonTextPathArg(pathV);
          return jsonbValue(jsonDeletePathKernel(jsonArgNode(target), path));
        }
        case "return_target":
          return target;
        default:
          throw jsonBadNullValueTreatment();
      }
    } else {
      // A non-NULL value (whatever the treatment says): jsonb_set.
      valueNode = jsonArgNode(valueV);
    }
  } else {
    if (
      target.kind === "null" ||
      pathV.kind === "null" ||
      valueV.kind === "null" ||
      flagV.kind === "null"
    ) {
      return nullValue();
    }
    valueNode = jsonArgNode(valueV);
  }
  const path = jsonTextPathArg(pathV);
  const node = jsonArgNode(target);
  const flag = flagV.kind === "bool" && flagV.value;
  const out =
    e.mode === "set"
      ? jsonSetPathKernel(node, path, valueNode, flag)
      : jsonInsertPathKernel(node, path, valueNode, flag);
  // Inserting a document inside another can deepen the result (json.md §6.4).
  jsonCheckDepth(out);
  return growthResult(m, e.args, jsonbValue(out));
}

function* evalJsonImageNodeSteps(
  e: Of<"jsonImage">,
  row: Row,
  env: EvalEnv,
  m: Meter,
): Steps<Value> {
  // A JSON-image function (json-sql-functions.md §2.2): to_json / to_jsonb / array_to_json /
  // row_to_json / JSON_SCALAR. STRICT. A finite timestamptz at any depth charges one timezone
  // unit, charged and guarded before rendering (the array → text cast's rule, timezones.md §9.5).
  m.charge(COSTS.operatorEval);
  const vals = yield* evalExpressionsSteps(e.args, row, env, m);
  if (vals.some((v) => v.kind === "null")) return nullValue();
  const value = vals[0]!;
  const pretty = vals.length === 2 && vals[1]!.kind === "bool" && vals[1]!.value;
  const zoned = zoneRenderCount(value);
  if (zoned > 0) {
    m.charge(COSTS.timezone * BigInt(zoned));
    m.guard();
  }
  const zone = env.exec.session.timeZone;
  if (e.func === "to_jsonb") {
    const node = datumToJsonb(value, e.valueType, zone);
    // An array or composite of json/jsonb nests them deeper (json.md §6.4).
    jsonCheckDepth(node);
    return growthResult(m, e.args, jsonbValue(node));
  }
  const out: string[] = [];
  if (e.func === "row_to_json") {
    if (value.kind !== "composite" || e.valueType.kind !== "composite") {
      throw new Error("resolver restricts row_to_json to a composite record");
    }
    compositeToJson(value.fields, e.valueType, pretty, zone, out);
  } else if (e.func === "array_to_json") {
    if (value.kind !== "array" || e.valueType.kind !== "array") {
      throw new Error("resolver restricts array_to_json to an array");
    }
    arrayToJson(value, e.valueType.elem, pretty, zone, out);
  } else {
    datumToJson(value, e.valueType, zone, out);
  }
  const text = out.join("");
  // A jsonb element or field can nest a deep document (json.md §6.4).
  jsonCheckTextDepth(text);
  return growthResult(m, e.args, jsonValue(text));
}

function* evalJsonObjectFromArraysNodeSteps(
  e: Of<"jsonObjectFromArrays">,
  row: Row,
  env: EvalEnv,
  m: Meter,
): Steps<Value> {
  // json_object / jsonb_object (json-sql-functions.md §2): build an object from text array(s).
  m.charge(COSTS.operatorEval);
  // STRICT: a NULL whole-array argument → SQL NULL, once every argument is evaluated
  // (functions.md §3: a strict call evaluates all its arguments).
  const vals: Value[] = [];
  for (const a of e.args) vals.push(yield* evalExprSteps(a, row, env, m));
  if (vals.some((v) => v.kind === "null")) return nullValue();
  const arrays: (string | null)[][] = [];
  const dims: number[][] = []; // each argument's shape — the pairing rules depend on it (below)
  for (const v of vals) {
    if (v.kind === "array") dims.push(v.dims);
    arrays.push(valueToOptTextArray(v));
  }
  // Pair up keys/values: one array of alternating k/v (even length), or two equal-length arrays. The
  // shape rules are PostgreSQL's (json-sql-functions.md §2): the one-array form takes a 1-D array
  // (even length) or a 2-D array of pairs (`{{k,v},…}`, else "array must have two columns"); the
  // two-array form takes two 1-D arrays of one length; anything deeper is 2202E "wrong number of
  // array subscripts". An empty (0-D) array builds `{}`.
  const pairs: [string | null, string | null][] = [];
  if (arrays.length === 1) {
    const flat = arrays[0]!;
    switch (dims[0]!.length) {
      case 0:
      case 1:
        if (flat.length % 2 !== 0) {
          throw engineError("array_subscript_error", "array must have even number of elements");
        }
        break;
      case 2:
        if (dims[0]![1] !== 2) {
          throw engineError("array_subscript_error", "array must have two columns");
        }
        break;
      default:
        throw engineError("array_subscript_error", "wrong number of array subscripts");
    }
    for (let i = 0; i < flat.length; i += 2) pairs.push([flat[i]!, flat[i + 1]!]);
  } else {
    if (dims[0]!.length > 1 || dims[0]!.length !== dims[1]!.length) {
      throw engineError("array_subscript_error", "wrong number of array subscripts");
    }
    if (arrays[0]!.length !== arrays[1]!.length) {
      throw engineError("array_subscript_error", "mismatched array dimensions");
    }
    for (let i = 0; i < arrays[0]!.length; i++) pairs.push([arrays[0]![i]!, arrays[1]![i]!]);
  }
  m.charge(COSTS.operatorEval * BigInt(pairs.length));
  m.guard();
  // A NULL key → 22004; a NULL value → JSON null, else a JSON string of its text.
  if (e.json) {
    const parts: string[] = [];
    for (const [k, v] of pairs) {
      if (k === null) throw objectKeyNull();
      const val = v === null ? "null" : jsonCompactOut({ kind: "string", value: v });
      parts.push(`${jsonCompactOut({ kind: "string", value: k })} : ${val}`);
    }
    return growthResult(m, e.args, jsonValue(`{${parts.join(", ")}}`));
  }
  const members: JsonMember[] = [];
  for (const [k, v] of pairs) {
    if (k === null) throw objectKeyNull();
    members.push({
      key: k,
      value: v === null ? { kind: "null" } : { kind: "string", value: v },
    });
  }
  return growthResult(m, e.args, jsonbValue(jsonMakeObject(members)));
}

function* evalJsonPathFnNodeSteps(
  e: Of<"jsonPathFn">,
  row: Row,
  env: EvalEnv,
  m: Meter,
): Steps<Value> {
  // A scalar jsonpath query function (P2, jsonpath.md §5). STRICT: a NULL argument → NULL.
  m.charge(COSTS.operatorEval);
  const vals = yield* evalExpressionsSteps(e.args, row, env, m);
  if (vals.some((v) => v.kind === "null")) return nullValue();
  // The jsonb_path_* functions take a vars object (one base object for .keyvalue() ids, checked
  // before evaluation even in silent mode) and a silent flag; the operators are PostgreSQL's
  // silent forms with no variables (jsonpath.md §3.1, §5).
  let vars: JsonPathVars = NO_VARS;
  let silent = true;
  const varsVal = vals[2];
  const silentVal = vals[3];
  if (varsVal?.kind === "jsonb" && silentVal?.kind === "bool") {
    checkVarsObject(varsVal.node);
    vars = { kind: "object", node: varsVal.node };
    silent = silentVal.value;
  }
  const opts = {
    exists: e.pathFnKind === "exists" || e.pathFnKind === "existsSilent",
    vars,
  };
  const res = evalJsonpath(vals[0]!, vals[1]!, opts, silent, env.environment.property(), m);
  if (res === null) return nullValue();
  const seq = res.seq;
  // Charge per produced item so a runaway `[*]` fan-out stays cost-proportional.
  m.charge(COSTS.operatorEval * BigInt(seq.length));
  m.guard();
  switch (e.pathFnKind) {
    case "exists":
    case "existsSilent":
      // Silent: a SQL/JSON error → SQL NULL.
      return res.errored ? nullValue() : boolValue(seq.length > 0);
    case "queryFirst":
      return seq.length > 0 ? jsonbValue(seq[0]!) : nullValue();
    case "queryArray": {
      // Wrapping the items in an array can deepen the result (json.md §6.4).
      const out: JsonNode = { kind: "array", elements: seq };
      jsonCheckDepth(out);
      return growthResult(m, e.args, jsonbValue(out));
    }
    case "match":
    case "matchSilent": {
      // jsonb_path_match: the path must produce EXACTLY one boolean item (or a JSON null —
      // an unknown predicate — which is SQL NULL). Silent (`@@`, or `silent => true`)
      // suppresses anything else to SQL NULL; an error ends the evaluation, and the items
      // found before it still decide.
      if (seq.length === 1 && seq[0]!.kind === "bool") {
        return boolValue(seq[0]!.value);
      }
      if (seq.length === 1 && seq[0]!.kind === "null") {
        return nullValue();
      }
      if (silent) return nullValue();
      throw engineError("singleton_sql_json_item_required", "single boolean result is expected");
    }
  }
}

function* evalJsonSqlFnNodeSteps(
  e: Of<"jsonSqlFn">,
  row: Row,
  env: EvalEnv,
  m: Meter,
): Steps<Value> {
  // A SQL/JSON query function JSON_EXISTS / JSON_VALUE / JSON_QUERY (json-sql-functions.md §5,
  // S2). A NULL context / path → NULL; a SQL/JSON (class-22) error honors ON ERROR.
  m.charge(COSTS.operatorEval);
  const cv = yield* evalExprSteps(e.args[0]!, row, env, m);
  const pv = yield* evalExprSteps(e.args[1]!, row, env, m);
  if (cv.kind === "null" || pv.kind === "null") return nullValue();
  // Reading a json context as jsonb (a `\u0000` / unpaired surrogate raises) is the context's
  // conversion, not path evaluation, so ON ERROR does not catch it — as in PostgreSQL
  // (json.md §4.2). The conversion canonicalizes it, as PostgreSQL casts it (jsonpath.md §5).
  const node = jsonpathContextNode(cv);
  if (pv.kind !== "jsonpath") {
    throw new Error("resolver restricts a jsonpath argument to jsonpath");
  }
  const compiled = jsonPathCompileMetered(pv.text, m, env.environment.property());
  // The PASSING values, evaluated after the context and path (as in PostgreSQL) and outside ON
  // ERROR: each is a base object for .keyvalue() ids (jsonpath.md §3.1).
  const passing = e.args.slice(2, 2 + e.passingNames.length);
  const defaults: JsonDefaults = {
    onEmpty: e.onEmptyDefault >= 0 ? e.args[e.onEmptyDefault]! : null,
    onError: e.onErrorDefault >= 0 ? e.args[e.onErrorDefault]! : null,
    row,
  };
  const bindings = yield* passingBindingsSteps(passing, e.passingNames, row, env, m);
  const vars: JsonPathVars = { kind: "passing", vars: bindings, count: passing.length };
  let seq: JsonNode[];
  try {
    seq = jsonPathEval(compiled, node, { exists: e.sqlKind === "exists", vars }, m);
  } catch (err) {
    // A SQL/JSON (data-exception) error from path navigation is caught by ON ERROR; anything
    // else (a cost abort, a missing variable, etc.) propagates.
    if (isSqljsonError(err)) {
      return yield* applyJsonBehaviorSteps(e.onError, "error", defaults, err, e.returning, env, m);
    }
    throw err;
  }
  m.charge(COSTS.operatorEval * BigInt(seq.length));
  m.guard();
  return yield* evalJsonSqlResultSteps(
    e.sqlKind,
    seq,
    e.returning,
    e.decimal,
    e.wrapper,
    e.onEmpty,
    e.onError,
    defaults,
    e.args.slice(0, 2 + e.passingNames.length).every(rexprIsConstant),
    env,
    m,
  );
}

function* evalSubqueryNodeSteps(e: Of<"subquery">, row: Row, env: EvalEnv, m: Meter): Steps<Value> {
  m.charge(COSTS.operatorEval);
  // A selected EXISTS probes its key set or index. The enclosing unary NOT
  // still negates and charges an anti-join in the normal expression order.
  if (e.existence) {
    const found = yield* env.exec.probeExistenceSteps(e.existence, row, env, m);
    return { kind: "bool", value: found !== e.negated };
  }
  // For other correlated subqueries, push the current outer row and
  // charge the cost of executing the original plan (grammar.md §26).
  if (env.runSubquerySteps === undefined)
    throw new Error("effectful expression requires runSubquerySteps");
  const r = yield* env.runSubquerySteps(e.plan, [...env.outer, row]);
  m.chargeNested(r.cost);
  // The charged result is consumed by this expression and released once it has been used
  // (memory.md §5.3).
  const held = m.query.measureRows(r.rows);
  let out: Value;
  if (e.subKind === "scalar") {
    if (r.rows.length > 1) {
      throw engineError(
        "cardinality_violation",
        "more than one row returned by a subquery used as an expression",
      );
    }
    // 0 rows -> NULL (the static type was settled at resolve).
    out = r.rows.length === 0 ? nullValue() : subqueryRowValue(r.rows[0]!, e.rowValued);
  } else if (e.subKind === "array") {
    out = arraySubquery(e.plan, r.rows);
  } else if (e.subKind === "exists") {
    // EXISTS ignores the select list entirely and is never NULL.
    out = { kind: "bool", value: r.rows.length > 0 !== e.negated };
  } else if (e.subKind === "quantified") {
    // A correlated quantified subquery (array-functions.md §11.6): gather the body's single
    // column into an array and run the SAME 3VL fold as the array form.
    const lv = yield* evalExprSteps(e.lhs!, row, env, m);
    const elements = r.rows.map((rr) => subqueryRowValue(rr, e.rowValued));
    // A host implicit cast reconciling the body's column converts each value (host-types.md §5.2).
    m.charge(convertMembershipValues(env.exec, e.hostFn, elements, e.elemConv));
    out = quantifiedMembership(
      e.op!,
      e.all!,
      e.rowValued,
      lv,
      arrayValue(elements),
      e.collation ?? null,
      m,
    );
  } else {
    // in
    const lv = yield* evalExprSteps(e.lhs!, row, env, m);
    const list = r.rows.map((rr) => subqueryRowValue(rr, e.rowValued));
    m.charge(convertMembershipValues(env.exec, e.hostFn, list, e.elemConv));
    out = inMembership(lv, list, e.negated, m);
  }
  m.releaseQuery(held);
  return out;
}

// An uncorrelated subquery (grammar.md §26): run it on its first use, then evaluate as the folded
// form — a constant, or the inValues / constant-array quantified membership. The run happens before
// the IN / quantified left operand is evaluated. Once it has run, the node evaluates without
// suspending (unless its operand does).
function evalInitPlanNode(e: Of<"initPlan">, row: Row, env: EvalEnv, m: Meter): EvalResult<Value> {
  const done = e.slot.result;
  if (done === null) return evalInitPlanNodeSteps(e, row, env, m);
  m.chargeNested(0n);
  return applyInitResult(e, done, row, env, m);
}

function* evalInitPlanNodeSteps(e: Of<"initPlan">, row: Row, env: EvalEnv, m: Meter): Steps<Value> {
  const res = yield* env.exec.forceInitPlanSteps(e.slot, env.params, env.ctes, m);
  const v = applyInitResult(e, res, row, env, m);
  return isPendingEval(v) ? yield* v : v;
}

function applyInitResult(
  e: Of<"initPlan">,
  res: InitResult,
  row: Row,
  env: EvalEnv,
  m: Meter,
): EvalResult<Value> {
  switch (res.kind) {
    case "scalar":
      return evalExprMaybeSteps(res.node, row, env, m);
    case "exists":
      return { kind: "bool", value: res.value };
    case "list": {
      m.charge(COSTS.operatorEval);
      const lv = evalExprMaybeSteps(e.lhs!, row, env, m);
      if (isPendingEval(lv)) return resumeInitList(e, res.list, lv, m);
      return inMembership(lv, res.list, e.slot.negated, m);
    }
    case "array": {
      m.charge(COSTS.operatorEval);
      const lv = evalExprMaybeSteps(e.lhs!, row, env, m);
      if (isPendingEval(lv)) return resumeInitArray(e, res.value, lv, m);
      const s = e.slot;
      return quantifiedMembership(
        s.op!,
        s.all!,
        s.rowValued,
        lv,
        res.value,
        s.collation ?? null,
        m,
      );
    }
  }
}

function* resumeInitList(
  e: Of<"initPlan">,
  list: Value[],
  pending: Steps<Value>,
  m: Meter,
): Steps<Value> {
  const lv = yield* pending;
  return inMembership(lv, list, e.slot.negated, m);
}

function* resumeInitArray(
  e: Of<"initPlan">,
  av: Value,
  pending: Steps<Value>,
  m: Meter,
): Steps<Value> {
  const lv = yield* pending;
  const s = e.slot;
  return quantifiedMembership(s.op!, s.all!, s.rowValued, lv, av, s.collation ?? null, m);
}

function* evalInValuesNodeSteps(e: Of<"inValues">, row: Row, env: EvalEnv, m: Meter): Steps<Value> {
  // A folded uncorrelated `IN (subquery)` — the list is constant; test membership per row.
  m.charge(COSTS.operatorEval);
  const lv = yield* evalExprSteps(e.lhs, row, env, m);
  return inMembership(lv, e.list, e.negated, m);
}

function* evalQuantifiedNodeSteps(
  e: Of<"quantified">,
  row: Row,
  env: EvalEnv,
  m: Meter,
): Steps<Value> {
  // A quantified array comparison `lhs op ANY/ALL(array)` (array-functions.md §11) — the array
  // spelling of IN, the 3VL fold over the array's flattened elements.
  m.charge(COSTS.operatorEval);
  const lv = yield* evalExprSteps(e.lhs, row, env, m);
  const av = yield* evalExprSteps(e.array, row, env, m);
  return quantifiedMembership(e.op, e.all, e.rowWise, lv, av, e.collation, m);
}

function* evalWidthBucketArrayNodeSteps(
  e: Of<"widthBucketArray">,
  row: Row,
  env: EvalEnv,
  m: Meter,
): Steps<Value> {
  // width_bucket(operand, thresholds) (array-functions.md §14): strict like a scalar function —
  // both operands are evaluated, then either one NULL yields NULL.
  m.charge(COSTS.operatorEval);
  const ov = yield* evalExprSteps(e.operand, row, env, m);
  const tv = yield* evalExprSteps(e.thresholds, row, env, m);
  if (ov.kind === "null" || tv.kind === "null") return nullValue();
  return widthBucketArray(ov, tv, e.collation, m);
}

// widthBucketArray is width_bucket(operand, thresholds) (array-functions.md §14) — PostgreSQL's
// width_bucket_array ported step for step. Both arguments are non-NULL here (the node is strict). A
// multidimensional array is 2202E and a NULL element 22004 (checked in that order, before any search,
// as PG does). Then the binary search over the thresholds (ASSUMED sorted ascending — not checked, so
// an unsorted array yields whatever the search lands on, exactly as in PG): mid = (left+right)/2;
// operand < thresholds[mid] moves right to mid, else left to mid+1; the result is the final left —
// the number of thresholds <= operand. A NaN float operand sorts at or above every threshold, so it
// returns the element count without searching (PG's float8 shortcut). Each search step charges one
// operator_eval plus the size-scaled work of the comparison, guarded — collate per code point of a
// collated text pair, else decimal_work / varlen_compare — metered like an explicit `<` (the
// GREATEST/LEAST rule, cost.md §3).
export function widthBucketArray(
  operand: Value,
  thresholds: Value,
  collation: Collation | null,
  m: Meter,
): Value {
  if (thresholds.kind !== "array") {
    throw new Error("BUG: the resolver requires an array thresholds argument");
  }
  if (thresholds.dims.length > 1) {
    throw engineError("array_subscript_error", "thresholds must be one-dimensional array");
  }
  if (thresholds.elements.some((t) => t.kind === "null")) {
    throw engineError("null_value_not_allowed", "thresholds array must not contain NULLs");
  }
  let left = 0;
  let right = thresholds.elements.length;
  if ((operand.kind === "f32" || operand.kind === "f64") && Number.isNaN(operand.value)) {
    return intValue(BigInt(right));
  }
  while (left < right) {
    const mid = Math.floor((left + right) / 2);
    const t = thresholds.elements[mid]!;
    m.charge(COSTS.operatorEval);
    let c: number;
    const pair = collation !== null ? stringPair(operand, t) : null;
    if (collation !== null && pair !== null) {
      m.charge(COSTS.collate * BigInt(codePointCount(pair[0]) + codePointCount(pair[1])));
      m.guard();
      c = collatedCmp(collation, pair[0], pair[1]);
    } else {
      m.charge(decimalWorkCost(decimalCmpWork(operand, t) - 1));
      m.charge(varlenCompareCost(varlenCompareWork(operand, t) - 1));
      m.guard();
      c = widthBucketCmp(operand, t);
    }
    if (c < 0) right = mid;
    else left = mid + 1;
  }
  return intValue(BigInt(left));
}

// widthBucketCmp is the total order of width_bucket's operand against one threshold: an integer and
// a decimal compare by value, an f32 and an f64 by the float total order, anything else by valueCmp.
function widthBucketCmp(operand: Value, t: Value): number {
  if (operand.kind === "int" && t.kind === "decimal") {
    return Decimal.fromBigInt(operand.int).cmpValue(t.dec);
  }
  if (operand.kind === "decimal" && t.kind === "int") {
    return operand.dec.cmpValue(Decimal.fromBigInt(t.int));
  }
  if (
    (operand.kind === "f32" || operand.kind === "f64") &&
    (t.kind === "f32" || t.kind === "f64")
  ) {
    return floatTotalCmp(operand.value, t.value);
  }
  return valueCmp(operand, t);
}

// subqueryRowValue is the value one subquery body row contributes (§26): its single column, or —
// for a ROW-VALUED subquery — all of its columns packaged as one anonymous composite.
export function subqueryRowValue(row: Value[], rowValued: boolean): Value {
  return rowValued ? compositeValue(row) : row[0]!;
}

// quantifiedMembership is the three-valued membership fold for `lhs op ANY/ALL(array)`
// (array-functions.md §11), the generalization of inMembership to all five comparison operators and
// both quantifiers. A NULL array -> NULL; otherwise, over the flattened elements, ANY/SOME (all=false)
// is the OR-fold (TRUE if any `lhs op e` is TRUE, else NULL if any is NULL, else FALSE; empty ->
// FALSE) and ALL (all=true) the AND-fold (FALSE if any is FALSE, else NULL if any is NULL, else TRUE;
// empty -> TRUE). Each element comparison charges one operator_eval (+ size-scaled decimal_work),
// exactly like inMembership, so max_cost bounds the walk (54P01).
//
// `rowWise` is the folded ROW-VALUED subquery form (grammar.md §26): each element compares by the
// row-constructor 3VL (rowCmp3) rather than quantifiedCmp3's composite total order.
export function quantifiedMembership(
  op: BinaryOp,
  all: boolean,
  rowWise: boolean,
  lv: Value,
  av: Value,
  collation: Collation | null,
  m: Meter,
): Value {
  if (av.kind === "null") return nullValue();
  if (av.kind !== "array") throw new Error("BUG: the resolver requires an array right operand");
  if (!all && !rowWise && op === "eq" && lv.kind === "int")
    return inMembership(lv, av.elements, false, m);
  let anyNull = false;
  for (const e of av.elements) {
    m.charge(COSTS.operatorEval);
    m.charge(decimalWorkCost(decimalCmpWork(lv, e) - 1));
    m.guard();
    // A collated ORDERING comparison of two text values sorts by the collation (spec/design/
    // collation.md §1 "IN / ANY / ALL"), charging collate per code point like the "compare" node.
    let t: ThreeValued;
    const pair = stringPair(lv, e);
    if (
      collation !== null &&
      (op === "lt" || op === "gt" || op === "le" || op === "ge") &&
      pair !== null
    ) {
      m.charge(COSTS.collate * BigInt(codePointCount(pair[0]) + codePointCount(pair[1])));
      m.guard();
      const c = collatedCmp(collation, pair[0], pair[1]);
      let res: boolean;
      switch (op) {
        case "lt":
          res = c < 0;
          break;
        case "gt":
          res = c > 0;
          break;
        case "le":
          res = c <= 0;
          break;
        default: // "ge"
          res = c >= 0;
      }
      t = res ? "true" : "false";
    } else if (
      collation !== null &&
      (op === "lt" || op === "gt" || op === "le" || op === "ge") &&
      lv.kind === "array" &&
      e.kind === "array"
    ) {
      // Two text[] values (an array-valued `x op ANY/ALL (SELECT …)`) walk their element pairs
      // under the collation, charging collate per compared pair (collation.md §11).
      const c = collatedArrayCmp(collation, lv, e, m);
      let res: boolean;
      switch (op) {
        case "lt":
          res = c < 0;
          break;
        case "gt":
          res = c > 0;
          break;
        case "le":
          res = c <= 0;
          break;
        default: // "ge"
          res = c >= 0;
      }
      t = res ? "true" : "false";
    } else {
      t = rowWise ? rowCmp3(op, lv, e) : quantifiedCmp3(op, lv, e);
    }
    if (t === "true") {
      // ANY short-circuits TRUE; ALL keeps going (TRUE is its neutral element).
      if (!all) return { kind: "bool", value: true };
    } else if (t === "false") {
      // ALL short-circuits FALSE; ANY keeps going (FALSE is its neutral element).
      if (all) return { kind: "bool", value: false };
    } else {
      anyNull = true;
    }
  }
  // Drained without a short-circuit: a NULL seen -> UNKNOWN; else the quantifier's identity (ALL ->
  // TRUE, ANY -> FALSE — also the empty-array result).
  return anyNull ? nullValue() : { kind: "bool", value: all };
}

// rowCmp3 is the row-constructor three-valued comparison `x op e` (composite.md §5): the same
// eq3/lt3/gt3 decomposition the "compare" node evaluates, so a NULL field at the deciding position
// is UNKNOWN (PostgreSQL's row comparison against a subquery row).
export function rowCmp3(op: BinaryOp, x: Value, e: Value): ThreeValued {
  switch (op) {
    case "eq":
      return eq3(x, e);
    case "ne":
      return not3(eq3(x, e));
    case "lt":
      return lt3(x, e);
    case "gt":
      return gt3(x, e);
    case "le":
      return or3(lt3(x, e), eq3(x, e));
    default: // ge
      return or3(gt3(x, e), eq3(x, e));
  }
}

// quantifiedCmp3 is the per-element three-valued comparison `lhs op e` for a quantified node,
// normalizing a mixed-width float pair to f64 first (the resolver admits f32 vs f64,
// matching the compare node's promote — here the array elements are runtime values, so the widen
// happens per element). Bottoms out in the value module's eq3/lt3/gt3 kernels.
//
// A composite operand pair routes through the composite TOTAL ORDER (valueCmp), NOT the bare-ROW 3VL
// eq3/lt3/gt3 (array-functions.md §13): PostgreSQL's = ANY(addr[]) dispatches on the composite =
// operator = record_eq, which is DEFINITE with NULL fields comparable (ROW('a',NULL)::addr =
// ANY(ARRAY[ROW('a',NULL)::addr]) is TRUE), the same total order array_eq / @> already use for
// composite elements (array.md §5). A whole-element NULL is still UNKNOWN — the operator stays strict
// at the value level — so the resolver-guaranteed same-type pair is composite-vs-composite or
// composite-vs-NULL.
export function quantifiedCmp3(op: BinaryOp, x: Value, e: Value): ThreeValued {
  if (x.kind === "composite" || e.kind === "composite") {
    if (x.kind === "null" || e.kind === "null") return "unknown";
    const ord = valueCmp(x, e);
    let matched: boolean;
    switch (op) {
      case "eq":
        matched = ord === 0;
        break;
      case "ne":
        matched = ord !== 0;
        break;
      case "lt":
        matched = ord < 0;
        break;
      case "gt":
        matched = ord > 0;
        break;
      case "le":
        matched = ord <= 0;
        break;
      default: // ge
        matched = ord >= 0;
    }
    return matched ? "true" : "false";
  }
  if (x.kind === "f32" && e.kind === "f64") x = float64Value(x.value);
  else if (x.kind === "f64" && e.kind === "f32") e = float64Value(e.value);
  switch (op) {
    case "eq":
      return eq3(x, e);
    case "ne":
      return not3(eq3(x, e));
    case "lt":
      return lt3(x, e);
    case "gt":
      return gt3(x, e);
    case "le":
      return or3(lt3(x, e), eq3(x, e));
    default: // ge
      return or3(gt3(x, e), eq3(x, e));
  }
}

// likeMatch is the SQL LIKE matcher (spec/design/grammar.md §22): `%` matches any (possibly
// empty) run of characters, `_` exactly one character, and `\` (the default escape) makes the
// next pattern character literal. It iterates by Unicode CODE POINT via Array.from (NOT `str[i]`
// / charCodeAt, the UTF-16 trap) so astral characters match `_` — a CLAUDE.md §8 determinism
// surface. Two-pointer greedy backtracking, identical across cores. It throws a 22025 error when
// the escape character is the LAST pattern character reached during matching (PostgreSQL's "LIKE
// pattern must not end with escape character") — data-dependent, since an earlier mismatch
// returns false first.
export function likeMatch(subject: string, pattern: string): boolean {
  // A literal comparison needs no array of the subject's code points.
  const leading = pattern.startsWith("%");
  const trailing = pattern.endsWith("%");
  const literal = pattern.slice(leading ? 1 : 0, trailing ? -1 : undefined);
  if (!literal.includes("%") && !literal.includes("_") && !literal.includes("\\")) {
    if (leading && trailing) return subject.includes(literal);
    if (leading) return subject.endsWith(literal);
    if (trailing) return subject.startsWith(literal);
    return subject === literal;
  }
  const s = Array.from(subject);
  const p = Array.from(pattern);
  let si = 0;
  let pi = 0;
  // The last '%' position in the pattern (a backtrack point) and the subject index when it was
  // taken; -1 until a '%' has been seen.
  let starPi = -1;
  let starSi = 0;
  while (si < s.length) {
    if (pi < p.length && p[pi] === "\\") {
      // Escape: the next pattern character must match the subject literally.
      if (pi + 1 >= p.length) {
        throw engineError(
          "invalid_escape_sequence",
          "LIKE pattern must not end with escape character",
        );
      }
      if (s[si] === p[pi + 1]) {
        si++;
        pi += 2;
        continue;
      }
      // literal mismatch → fall through to backtrack
    } else if (pi < p.length && p[pi] === "_") {
      si++;
      pi++;
      continue;
    } else if (pi < p.length && p[pi] === "%") {
      starPi = pi;
      starSi = si;
      pi++;
      continue;
    } else if (pi < p.length && p[pi] === s[si]) {
      si++;
      pi++;
      continue;
    }
    // Mismatch: backtrack to the last '%' (it absorbs one more subject character), else no.
    if (starPi >= 0) {
      pi = starPi + 1;
      starSi++;
      si = starSi;
      continue;
    }
    return false;
  }
  // Subject consumed: any pattern remainder must be all '%' to match.
  while (pi < p.length && p[pi] === "%") pi++;
  return pi === p.length;
}

// evalArith computes an integer op with exact bigint, throwing 22012 on a zero divisor
// and 22003 if the result falls outside the declared result type (the i16+i16 →
// i16 boundary — spec/design/functions.md §7). The MinInt64/-1 cases trap to match the
// Rust/Go checked-op behaviour (bigint would not overflow on its own).
export function evalArith(op: BinaryOp, x: bigint, y: bigint, result: ScalarType): Value {
  let v: bigint;
  switch (op) {
    case "add":
      v = x + y;
      break;
    case "sub":
      v = x - y;
      break;
    case "mul":
      v = x * y;
      break;
    case "div":
      if (y === 0n) throw engineError("division_by_zero", "division by zero");
      if (x === I64_MIN && y === -1n) throw overflow(result);
      v = x / y; // bigint truncates toward zero
      break;
    default: // "mod"
      if (y === 0n) throw engineError("division_by_zero", "division by zero");
      // `x % -1` is mathematically 0 for every x; bigint computes it as 0n exactly (no
      // overflow). Unlike division, modulo by -1 has no out-of-range result, so it does NOT
      // trap — matching PostgreSQL and the i16/i32 widths (spec/design/types.md §3).
      v = x % y; // bigint remainder takes the dividend's sign
      break;
  }
  if (!inRange(result, v)) throw overflow(result);
  return intValue(v);
}

// evalFloatArith computes one IEEE float operation (float.md §5). The trap model (float.md §3):
//   - x / 0 and x % 0 trap 22012 (division_by_zero) for EVERY numerator except NaN — Inf/0 and 0/0
//     trap, only NaN/0 propagates to NaN (matching PG);
//   - a FINITE op whose true result overflows the float range to ±Inf traps 22003 (e.g. 1e308*10);
//   - an Inf/NaN OPERAND otherwise propagates by IEEE (Inf+1=Inf, Inf-Inf=NaN, NaN*0=NaN) — no trap.
// For f32 every result is Math.fround'd (true binary32 rounding — the TS-specific discipline);
// the overflow check is then re-applied because fround can push a finite double past binary32 range.
// `%` is IEEE remainder via JS `%` (which is fmod — truncated, dividend's sign), exact, never
// overflows.
export function evalFloatArith(op: BinaryOp, x: number, y: number, result: ScalarType): Value {
  const r = checkedFloatArith(op, x, y, result);
  return result === "f32" ? float32Value(r) : float64Value(r);
}

export function checkedFloatArith(op: BinaryOp, x: number, y: number, result: ScalarType): number {
  const f32 = result === "f32";
  const finiteInputs = Number.isFinite(x) && Number.isFinite(y);
  let r: number;
  switch (op) {
    case "add":
      r = x + y;
      break;
    case "sub":
      r = x - y;
      break;
    case "mul":
      r = x * y;
      break;
    case "div":
      // x / 0 traps for every numerator except NaN, which propagates (NaN/0 = NaN, matching PG).
      if (y === 0 && !Number.isNaN(x)) throw engineError("division_by_zero", "division by zero");
      r = x / y;
      break;
    default: // "mod"
      if (y === 0 && !Number.isNaN(x)) throw engineError("division_by_zero", "division by zero");
      r = x % y; // JS % is fmod: truncated, takes the dividend's sign; exact, finite for finite x,y
      break;
  }
  if (f32) r = Math.fround(r);
  // A finite-operand op that produced a non-finite result overflowed the (binary32 after fround, or
  // binary64) range → trap 22003. An Inf/NaN that came FROM an operand propagates and is NOT a trap.
  if (finiteInputs && !Number.isFinite(r)) throw overflow(result);
  // Underflow (PG float8_mul / float8_div, float.md §3): a product of two non-zero operands, or a
  // quotient of a non-zero dividend by a finite divisor, that rounds to exactly zero (at the result
  // width — after the fround) traps 22003 rather than yielding 0. +, - and % never underflow.
  if (r === 0 && floatUnderflowed(op, x, y)) throw floatUnderflow();
  return r;
}

// floatUnderflowed reports whether a zero result of op is PG's underflow: x * y with both operands
// non-zero, or x / y with a non-zero dividend and a finite divisor (1 / Infinity is a legitimate 0).
function floatUnderflowed(op: BinaryOp, x: number, y: number): boolean {
  if (op === "mul") return x !== 0 && y !== 0;
  if (op === "div") return x !== 0 && Number.isFinite(y);
  return false;
}

// evalFloatFunc evaluates a unary float scalar function (float.md §8) over a float value `x`,
// producing a value of width `result` (always f64 here except abs, whose result is the operand
// width). `places` is the second argument of round(x, n) (ignored by the others). An Inf/NaN operand
// propagates through the exact functions; the transcendentals call native Math.* (exempted — the R
// tag absorbs cross-core ULP differences). Domain / overflow errors trap (float.md §8):
//   sqrt(neg) → 22003; ln(0)/ln(neg) → 22003; exp overflow → 22003; sin/cos/tan never trap.
// PG's exact RADIANS_PER_DEGREE literal (float.c) — shared by radians/degrees so the single IEEE
// multiply/divide is byte-identical cross-core and matches PG (in-contract).
// biome-ignore lint/correctness/noPrecisionLoss: PG's float.c RADIANS_PER_DEGREE literal, kept verbatim so the f64 rounding is byte-identical cross-core and matches PG; trimming digits would diverge.
export const RADIANS_PER_DEGREE = 0.0174532925199432957692;
export function evalFloatFunc(
  func: ScalarFuncName,
  x: number,
  places: number,
  result: ScalarType,
): Value {
  const out = (r: number): Value => {
    // result is f64 for all but abs; abs's result is the operand width, so fround for f32.
    if (result === "f32") {
      const f = Math.fround(r);
      // abs cannot overflow (|finite| stays finite at the same width); a NaN/Inf propagates.
      return float32Value(f);
    }
    return float64Value(r);
  };
  switch (func) {
    case "abs":
      return out(Math.abs(x)); // |NaN| = NaN, |±Inf| = +Inf — propagation, no trap
    case "ceil":
      return out(Math.ceil(x));
    case "floor":
      return out(Math.floor(x));
    case "trunc":
      return out(Math.trunc(x));
    case "round":
      return out(roundFloatHalfAway(x, places));
    case "sqrt":
      // sqrt(neg) is a DOMAIN error → 2201F (PG dsqrt; NaN stays input-only). sqrt(NaN)=NaN,
      // sqrt(+Inf)=+Inf, sqrt(-0)=-0 all propagate. IEEE mandates sqrt correctly-rounded, so it is
      // in-contract.
      if (x < 0)
        throw engineError(
          "invalid_argument_for_power_function",
          "cannot take square root of a negative number",
        );
      return out(Math.sqrt(x));
    case "exp": {
      // exp overflow (e.g. exp(710)) → 22003; an exact result that rounds to 0 (exp(-746)) is the
      // underflow trap (PG dexp). A NaN/±Inf operand propagates (exp(+Inf)=+Inf, exp(-Inf)=0,
      // exp(NaN)=NaN). Transcendental — exempted (R tag).
      const r = Math.exp(x);
      if (Number.isFinite(x)) {
        if (!Number.isFinite(r)) throw overflow(result);
        if (r === 0) throw floatUnderflow();
      }
      return out(r);
    }
    case "ln":
      // ln(0) → 2201E; ln(neg) → 2201E (PG dlog1). ln(+Inf)=+Inf, ln(NaN)=NaN propagate.
      if (x === 0) throw engineError("invalid_argument_for_log", "cannot take logarithm of zero");
      if (x < 0)
        throw engineError("invalid_argument_for_log", "cannot take logarithm of a negative number");
      return out(Math.log(x));
    case "log10":
      if (x === 0) throw engineError("invalid_argument_for_log", "cannot take logarithm of zero");
      if (x < 0)
        throw engineError("invalid_argument_for_log", "cannot take logarithm of a negative number");
      return out(Math.log10(x));
    case "sin":
    case "cos":
    case "tan":
    case "cot":
      // The circular functions are undefined at ±Infinity: PG raises 22003 "input is out of
      // range" (dsin/dcos/dtan/dcot) rather than returning NaN; a NaN operand propagates.
      if (!Number.isFinite(x) && !Number.isNaN(x)) throw floatInputOutOfRange();
      if (func === "sin") return out(Math.sin(x));
      if (func === "cos") return out(Math.cos(x));
      if (func === "tan") return out(Math.tan(x));
      // cot(x) = 1/tan(x) (no Math.cot; 1/tan bit-matches PG). cot(0) = +Inf (no trap).
      return out(1 / Math.tan(x));
    case "cbrt":
      // cbrt has no domain restriction: cbrt(-8) = -2, cbrt(±Inf) = ±Inf, cbrt(NaN) = NaN.
      return out(Math.cbrt(x));
    case "radians":
      // radians/degrees — a single correctly-rounded IEEE op (multiply/divide) by PG's exact
      // RADIANS_PER_DEGREE literal (float.c), so byte-identical cross-core (in-contract). They are
      // PG's float8_mul / float8_div, so they carry the §3/§5 overflow and underflow traps:
      // degrees(1e308) overflows, radians(5e-324) underflows to 0 — both 22003.
      return evalFloatArith("mul", x, RADIANS_PER_DEGREE, "f64");
    case "degrees":
      return evalFloatArith("div", x, RADIANS_PER_DEGREE, "f64");
    case "asin":
      // asin domain is [-1, 1]: a finite |x| > 1 (and ±Inf, magnitude > 1) is out of range →
      // 22003, exactly PG; a NaN operand propagates (no trap).
      if (!Number.isNaN(x) && (x < -1 || x > 1))
        throw engineError("numeric_value_out_of_range", "input is out of range");
      return out(Math.asin(x));
    case "acos":
      // acos shares asin's domain [-1, 1]: |x| > 1 (or ±Inf) → 22003, NaN propagates.
      if (!Number.isNaN(x) && (x < -1 || x > 1))
        throw engineError("numeric_value_out_of_range", "input is out of range");
      return out(Math.acos(x));
    case "atan":
      // atan is defined on all of ℝ (no domain trap); atan(±Inf) = ±π/2, atan(NaN) = NaN.
      return out(Math.atan(x));
    case "sinh":
      // sinh/cosh overflow to ±Inf with NO trap (PG-faithful, unlike exp/pow). NaN propagates.
      return out(Math.sinh(x));
    case "cosh":
      return out(Math.cosh(x));
    case "tanh":
      return out(Math.tanh(x));
    case "asinh":
      return out(Math.asinh(x));
    case "acosh":
      // acosh domain [1, ∞): a finite x < 1 → 22003 (a NaN propagates, acosh(+Inf) = +Inf).
      if (!Number.isNaN(x) && x < 1)
        throw engineError("numeric_value_out_of_range", "input is out of range");
      return out(Math.acosh(x));
    case "atanh":
      // atanh domain [-1, 1]: a finite |x| > 1 (and ±Inf) → 22003; atanh(±1) = ±Inf is admissible.
      if (!Number.isNaN(x) && (x < -1 || x > 1))
        throw engineError("numeric_value_out_of_range", "input is out of range");
      return out(Math.atanh(x));
    case "sign":
      // sign over a float (EXACT, in-contract): sign(NaN) = sign(±0) = 0, sign(±Inf) = ±1 (PG
      // dsign tests x > 0 / x < 0, so a NaN falls through to 0).
      return out(x > 0 ? 1 : x < 0 ? -1 : 0);
    default:
      throw typeError("internal: unsupported float scalar function " + func);
  }
}

// evalFloatPow evaluates pow(x, y) → f64 (float.md §8): native Math.pow (transcendental,
// exempted), trapping 22003 on a finite-input overflow to ±Inf (e.g. pow(10, 400)); a NaN/±Inf
// operand propagates per IEEE. result is f64 (the catalog), so no fround.
export function evalFloatPow(x: number, y: number, result: ScalarType): Value {
  const r = floatPow(x, y, result);
  return result === "f32" ? float32Value(Math.fround(r)) : float64Value(r);
}

// floatPow is PostgreSQL's dpow (float.c) over binary64 (float.md §8): the POSIX NaN rules first
// (NaN^0 = 1, 1^NaN = 1, every other NaN input yields NaN), then the SQL-standard domain errors
// 2201F (0^negative; negative^non-integer), then the infinite cases resolved explicitly per POSIX
// (never trapped), and finally the native pow with the finite overflow (±Inf → 22003) and underflow
// (a non-zero base whose power rounds to 0 → 22003) traps.
function floatPow(x: number, y: number, result: ScalarType): number {
  if (Number.isNaN(x)) return Number.isNaN(y) || y !== 0 ? NaN : 1;
  if (Number.isNaN(y)) return x !== 1 ? NaN : 1;
  if (x === 0 && y < 0)
    throw engineError(
      "invalid_argument_for_power_function",
      "zero raised to a negative power is undefined",
    );
  if (x < 0 && Math.floor(y) !== y)
    throw engineError(
      "invalid_argument_for_power_function",
      "a negative number raised to a non-integer power yields a complex result",
    );
  if (!Number.isFinite(y)) {
    const absx = Math.abs(x);
    if (absx === 1) return 1;
    if (y > 0) return absx > 1 ? y : 0;
    return absx > 1 ? 0 : -y;
  }
  if (!Number.isFinite(x)) {
    if (y === 0) return 1;
    if (x > 0) return y > 0 ? x : 0;
    // x = -Inf: y is an integer (the domain check above); the sign follows its parity.
    const yOdd = Math.floor(y / 2) !== y / 2;
    if (y > 0) return yOdd ? x : -x;
    return yOdd ? -0 : 0;
  }
  const r = x ** y;
  if (Number.isNaN(r)) {
    // Every domain error was handled above, so a NaN can only be a libm quirk for a huge |y| (PG's
    // glibc-bug branch): resolve it as PG does.
    const absx = Math.abs(x);
    if (x === 0) return 0;
    if (absx === 1) return 1;
    if (y >= 0 === absx > 1) throw overflow(result);
    throw floatUnderflow();
  }
  if (!Number.isFinite(r)) throw overflow(result);
  if (r === 0 && x !== 0) throw floatUnderflow();
  return r;
}

// roundFloatHalfAway rounds a float to `places` decimal places, HALF AWAY FROM ZERO (jed's one
// mode — float.md §8). For an Inf/NaN it returns the value unchanged (propagation). It scales by
// 10^places, rounds half-away (negatives by magnitude — Math.round is half-UP, wrong for ties), then
// unscales. Done in binary64; the caller frounds for a f32 result of round (catalog result is
// f64, so in practice no fround). Note: this is approximate at the binary level (the scale
// factor is not exactly representable) — acceptable since float rounding is in the R-tag surface.
export function roundFloatHalfAway(x: number, places: number): number {
  if (!Number.isFinite(x)) return x;
  const f = 10 ** places;
  if (f === 0) return x < 0 || Object.is(x, -0) ? -0 : 0;
  if (!Number.isFinite(f)) {
    if (places >= 324) return x;
    // 10^309..10^323 overflows binary64, but rounding a subnormal can still change it.
    const result = Number(Decimal.exactFromFloat64(x).roundPlaces(places).render());
    return result === 0 && (x < 0 || Object.is(x, -0)) ? -0 : result;
  }
  const scaled = x * f;
  if (!Number.isFinite(scaled)) return x;
  const r = scaled < 0 ? -Math.round(-scaled) : Math.round(scaled);
  return r / f;
}

// evalCast evaluates a (non-NULL) CAST to target. int→int range-checks (22003); int→decimal
// widens then coerces to the typmod; decimal→int rounds half-away to scale 0 then range-checks
// (22003); decimal→decimal re-scales to the typmod (spec/design/decimal.md §6).
// scalarToText renders one non-null scalar as text — the any-scalar → text cast (spec/types/casts.toml,
// types.md §5). Every type uses its own output form, the same text a result cell renders (render),
// except timestamptz, which renders in the SESSION zone (timezones.md §9.5) and charges the timezone
// unit for a finite instant (±infinity consult no zone). Shared by the scalar cast and the
// element-wise T[] → text[] cast.
function scalarToText(v: Value, env: EvalEnv, m: Meter): string {
  switch (v.kind) {
    case "text":
    case "bpchar":
    case "json":
    case "jsonpath":
      return v.text;
    case "timestamptz": {
      if (v.micros === NEG_INFINITY || v.micros === POS_INFINITY) return renderValue(v);
      m.charge(COSTS.timezone);
      m.guard();
      return renderTimestamptzIn(env.exec.session.timeZone, v.micros);
    }
    case "host":
      // A host type naming timestamptz_io renders as timestamptz does (builtin-registration.md §7
      // step 6c item 6c).
      return v.entry?.zoneOutput === true ? hostTextIn(v, env.exec, m) : renderValue(v);
    default:
      return renderValue(v);
  }
}

// applyFloatConv converts v by c: 22003 where a decimal overflows or underflows f64, exactly as the
// cast node (castToFloat). A NULL value or field stays NULL.
export function applyFloatConv(c: FloatConv, v: Value): Value {
  if (v.kind === "null") return v;
  if (c.toF64) return evalCast(v, "f64", null);
  if (v.kind !== "composite") return v;
  return {
    kind: "composite",
    fields: v.fields.map((f, i) => {
      const fc = c.fields[i];
      return fc === undefined || fc === null ? f : applyFloatConv(fc, f);
    }),
  };
}

// castBetweenByteClasses is an intrinsic cast between the bytes(n) and varbytes classes' preloaded
// types (uuid ⇄ bytea, jed casts PG lacks; casts.toml, types.md §14) into target h: the source's raw
// bytes, exactly n of them into bytes(n); any other length traps 22P02 (the wrong-width body — no
// PG code to match).
export function castBetweenByteClasses(v: Value, h: HostTypeEntry): Value {
  if (v.kind !== "host" || v.body === undefined) {
    throw new Error("BUG: a byte-class cast over a value with no body");
  }
  const body = v.body;
  if (h.cls === "bytes" && body.length !== h.width) {
    throw engineError(
      "invalid_text_representation",
      `invalid length for type ${h.name}: ${body.length} bytes (expected ${h.width})`,
    );
  }
  return { kind: "host", type: h.name, body, entry: h };
}

// castIntoEntry is a cast into a built-in type with no scalar member whose values are inline (json,
// jsonb, jsonpath; builtin-registration.md §3.6 item 5): casts.toml's casts into it (text, bpchar,
// jsonb → json; text, bpchar, json → jsonb; text, bpchar → jsonpath) are PostgreSQL's I/O casts
// (json.md §6.1), the source's text read by the type's input (22P02 on malformed text): into json,
// text validates and keeps its bytes and jsonb renders its canonical form; into jsonb, the text parses
// and canonicalizes. A codec with a session input reads the text by it under the session, metered
// (text → jsonpath compiles per row under the session's casing table, charged as jsonpath_compile,
// jsonpath.md §7; 42601 malformed). A value of the type itself is the identity.
function castIntoEntry(v: Value, h: HostTypeEntry, env: EvalEnv, m: Meter): Value {
  if (v.kind === h.valueKind) return v;
  // jsonb_out's canonical text is well-formed json, so the input's check is skipped.
  if (v.kind === "jsonb" && h.valueKind === "json") return jsonValue(jsonbOut(v.node));
  const text = scalarToText(v, env, m);
  // timestamptz's input reads an offset-less wall clock in the session zone (timezones.md §9.3).
  if (h.zoneInput !== null) return parseTypeInputIn(h, text, env.exec.inputZone());
  if (h.sessionInput !== null) {
    return {
      kind: h.valueKind,
      text: h.sessionInput(text, env.environment.property(), m),
    } as Value;
  }
  return parseTypeInput(h, text);
}

export function evalCast(v: Value, target: ScalarType, typmod: DecimalTypmod | null): Value {
  // The JSON cast matrix (spec/design/json.md §6.1): a cast into json or jsonb is castIntoEntry's.
  if (v.kind === "text") {
    // text → interval (types.md §5): the literal's own input per row — parseInterval
    // (22007/22008). text → bytea is the entry's I/O cast (a compositeCast node).
    if (isInterval(target)) return intervalValue(parseInterval(v.text));
    // text → numeric/boolean (the runtime-text-cast slice, grammar.md §36): the same per-row
    // coercion the `type 'string'` literal folds at resolve, run here over the runtime string. The
    // resolver admits only int/decimal/float/bool targets for a text source
    // (interval/bytea/json/jsonb are the arms above). Malformed → 22P02, out of range → 22003 (per row).
    if (isBool(target)) return boolValue(parseBoolLiteral(v.text));
    if (isDecimal(target)) return decimalValue(coerceDecimal(parseDecimalLiteral(v.text), typmod));
    if (isFloat(target)) {
      const n = parseFloatLiteral(v.text, target);
      return target === "f32" ? float32Value(n) : float64Value(n);
    }
    // An int target (i16/i32/i64): parseIntLiteral range-checks against target (22003).
    return intValue(parseIntLiteral(v.text, target));
  }
  // uuid ⇄ bytea is castBetweenByteClasses (each target is its entry, which has no scalar member).
  if (v.kind === "host" && (v.entry === UUID_HOST || v.entry === BYTEA_HOST)) {
    throw new Error("BUG: resolver rejects this uuid or bytea cast target");
  }
  // json ⇄ jsonb and their identities are castIntoEntry's (json → text and jsonb → text are
  // scalarToText's).
  if (v.kind === "json" || v.kind === "jsonb") {
    throw new Error("BUG: resolver rejects this json cast target");
  }
  if (v.kind === "bool") {
    // boolean → boolean is the identity cast (`x::boolean` on a boolean). boolean → i32 (the
    // boolean cast slice, casts.toml): true → 1, false → 0. The resolver guarantees the only
    // non-bool target is i32.
    if (isBool(target)) return v;
    return intValue(v.value ? 1n : 0n);
  }
  if (v.kind === "int") {
    // i32 → boolean (the boolean cast slice, casts.toml): 0 → false, any nonzero (incl. negative)
    // → true. The resolver guarantees the source is i32, so v.int is already in i32 range.
    if (isBool(target)) return boolValue(v.int !== 0n);
    if (isDecimal(target)) return decimalValue(coerceDecimal(Decimal.fromBigInt(v.int), typmod));
    // int → float (explicit, lossy): nearest binary representable at the target width. Exact
    // for |int| ≤ 2^53; a larger i64 may round. Never traps (float.md §6).
    if (isFloat(target))
      return makeFloat(
        target,
        target === "f32" ? float32FromText(v.int.toString()) : Number(v.int),
      );
    if (!inRange(target, v.int)) throw overflow(target);
    return intValue(v.int);
  }
  if (v.kind === "decimal") {
    if (isDecimal(target)) return decimalValue(coerceDecimal(v.dec, typmod));
    // decimal → float (explicit, lossy): nearest binary to the exact decimal at the target width.
    // A huge decimal → ±Inf traps 22003 rather
    // than yielding Infinity (the finite-overflow rule, float.md §6).
    if (isFloat(target)) {
      const d = target === "f32" ? float32FromText(v.dec.render()) : Number(v.dec.render());
      if (!Number.isFinite(d)) throw overflow(target);
      const f = makeFloat(target, d);
      // A non-zero decimal that rounds to 0 at the width underflowed → 22003 (float.md §6).
      if ((f as { value: number }).value === 0 && !v.dec.isZero()) throw floatUnderflow();
      return f;
    }
    const n = v.dec.toBigIntRound();
    if (n === null || !inRange(target, n)) throw overflow(target);
    return intValue(n);
  }
  if (v.kind === "f32" || v.kind === "f64") {
    // float → float (the tower): f32 → f64 lossless (widen); f64 → f32 frounds
    // (lossy), trapping 22003 if a finite double rounds beyond binary32 range. float→float never
    // converts a NaN/±Inf to an error — those are first-class values that propagate (float.md §6).
    if (isFloat(target)) return makeFloatCast(target, v.value);
    // float → int (explicit): round HALF AWAY FROM ZERO to an integer, range-check (22003). NaN/
    // ±Inf → 22003 (NaN stays input-only — a float never becomes a NaN integer; float.md §6). A
    // documented PG divergence (PG rounds half-to-even; jed keeps one engine-wide mode).
    if (isInteger(target)) {
      if (!Number.isFinite(v.value)) throw overflow(target);
      const n = floatToIntHalfAway(v.value);
      if (!inRange(target, n)) throw overflow(target);
      return intValue(n);
    }
    // float → decimal (explicit): the EXACT decimal of the binary value (float.md §6 — the unique
    // exact value of the IEEE float, NOT Number#toString's shortest round-trip, which would diverge
    // cross-core), then the typmod's scale coercion. NaN/±Inf → 22003 (decimal is finite).
    if (isDecimal(target)) {
      if (!Number.isFinite(v.value)) throw overflow(target);
      const exact =
        v.kind === "f32" ? Decimal.exactFromFloat32(v.value) : Decimal.exactFromFloat64(v.value);
      return decimalValue(coerceDecimal(exact, typmod));
    }
    throw typeError("internal: unsupported float cast target");
  }
  throw typeError("internal: non-numeric cast operand");
}

// makeFloat builds a float Value at `ty`, trapping 22003 if a finite-source value rounds to ±Inf
// (the finite-overflow rule; the source here is already finite — only f32 rounding can push a
// finite double beyond binary32 range). Used by int/decimal → float.
export function makeFloat(ty: ScalarType, n: number): Value {
  const r = ty === "f32" ? Math.fround(n) : n;
  if (!Number.isFinite(r)) throw overflow(ty);
  return ty === "f32" ? float32Value(r) : float64Value(r);
}

// makeFloatCast builds a float Value at `ty` from a float SOURCE value, where a NaN/±Inf source is
// preserved (it propagates — float→float is not a finite operation). Only a FINITE double that
// frounds past binary32 range traps 22003. Used by float → float casts.
export function makeFloatCast(ty: ScalarType, n: number): Value {
  if (ty === "f64") return float64Value(n);
  const r = Math.fround(n);
  // A finite double beyond binary32 range frounds to ±Inf → trap; a NaN/±Inf source stays as-is.
  if (Number.isFinite(n) && !Number.isFinite(r)) throw overflow(ty);
  // A non-zero double that frounds to 0 underflowed binary32 → 22003 (PG float84, float.md §6).
  if (r === 0 && n !== 0) throw floatUnderflow();
  return float32Value(r);
}

// floatToIntHalfAway rounds a finite float to a bigint, HALF AWAY FROM ZERO (jed's one rounding
// mode — decimal.md §3; float.md §6). Math.round rounds half UP (toward +Inf), which differs for
// negative ties (Math.round(-2.5) = -2, want -3), so negatives are handled by magnitude. BigInt of
// a non-integer JS number throws, so the rounded (integral) double is converted.
export function floatToIntHalfAway(v: number): bigint {
  const r = v < 0 ? -Math.round(-v) : Math.round(v);
  return BigInt(r);
}

// toDecimal widens a numeric value to Decimal (an integer operand of decimal arithmetic).
export function toDecimal(v: Value): Decimal {
  if (v.kind === "decimal") return v.dec;
  if (v.kind === "int") return Decimal.fromBigInt(v.int);
  // An integer class's host value (an aggregate naming an integer kernel over a host type,
  // extensibility.md §4.2.5) is its carrier.
  if (v.kind === "host" && v.int !== undefined) return Decimal.fromBigInt(v.int);
  throw typeError("internal: non-numeric decimal operand");
}

// decimalArithWork is the decimal_work W of an arithmetic node — which group-count formula
// applies per op (spec/design/cost.md §3 "decimal_work"). The evaluator charges W − 1 before
// the op runs.
export function decimalArithWork(op: BinaryOp, a: Decimal, b: Decimal): number {
  switch (op) {
    case "add":
    case "sub":
      return workLinear(a, b);
    case "mul":
      return workMul(a, b);
    case "div":
      return workDiv(a, b);
    default: // "mod"
      return workMod(a, b);
  }
}

// decimalWorkCost and varlenCompareCost are decimal_work × k and varlen_compare × k (k = W − 1 >= 0),
// shared for the small k nearly every charge uses, so a per-row charge builds no bigint.
export const decimalWorkCost: (k: number) => bigint = smallMultiples(COSTS.decimalWork);
export const varlenCompareCost: (k: number) => bigint = smallMultiples(COSTS.varlenCompare);

// decimalCmpWork is the decimal_work W of a comparison over a decimal(-promotable) pair — the
// aligned linear formula after int→decimal promotion; 1 (no charge) for any other pair,
// including a NULL side, where no decimal compare runs (spec/design/cost.md §3 "decimal_work").
export function decimalCmpWork(a: Value, b: Value): number {
  if (a.kind === "decimal" && b.kind === "decimal") return workLinear(a.dec, b.dec);
  if (a.kind === "decimal" && b.kind === "int") return workLinearInt(a.dec, b.int);
  if (a.kind === "int" && b.kind === "decimal") return workLinearInt(b.dec, a.int);
  if (a.kind === "host" && b.kind === "host") {
    // Two values of a decimal-class host type compare as decimals do (host-types.md §10).
    const ac = a.carried;
    const bc = b.carried;
    if (ac?.kind === "decimal" && bc?.kind === "decimal") return workLinear(ac.dec, bc.dec);
  }
  return 1;
}

// varlenCompareWork is the varlen_compare W of a comparison over a variable-length scalar pair —
// the SHORTER operand's length (code points for text, bytes for bytea), clamped to >= 1. A byte /
// code-point comparison stops at the first differing position or the end of the shorter operand,
// so min is a true upper bound on the work (spec/design/cost.md §3 "varlen_compare"). Any other
// pair — including a NULL side or a non-varlen type — returns 1 (no charge). codePointCount counts
// code points (NOT s.length — the UTF-16 trap, CLAUDE.md §8).
export function varlenCompareWork(a: Value, b: Value): number {
  let n: number;
  if (a.kind === "text" && b.kind === "text") {
    n = Math.min(codePointCount(a.text), codePointCount(b.text));
  } else if (a.kind === "bpchar" && b.kind === "bpchar") {
    // A bpchar pair compares its stripped values (bpchar.md §11).
    n = Math.min(codePointCount(bpcharTrim(a.text)), codePointCount(bpcharTrim(b.text)));
  } else if (
    a.kind === "host" &&
    b.kind === "host" &&
    a.body !== undefined &&
    b.body !== undefined &&
    a.entry?.cls !== "bytes"
  ) {
    // A varbytes host value is a bytea body, metered as bytea is (host-types.md §10,
    // layout-classes.md §10); an integer or bytes(n) value is a fixed-width scalar.
    n = Math.min(a.body.length, b.body.length);
  } else {
    return 1;
  }
  return n < 1 ? 1 : n;
}

// opCostOverrides maps an operator NAME to its per-operator cost base, for the catalog operator rows
// whose cost is non-default (functions.md §8). Empty while every built-in uses the uniform
// operatorEval; authoring a cost in catalog.toml populates it (a pure data change, no code). The
// cost === 0 sentinel means "use operatorEval". Built once at module load from the process-wide
// built-in registry (builtin-registration.md §2).
export const opCostOverrides: Map<string, bigint> = new Map(
  builtinTier()
    .operators.filter((o) => o.cost !== 0)
    .map((o) => [o.name, BigInt(o.cost)]),
);

// operatorCost is the cost an operator's evaluation charges: its catalog cost base if authored, else
// the uniform operatorEval (cost.md §3). The size===0 fast path keeps the common all-default case a
// single check, so no per-node map lookup happens until a weight is actually tuned. The arithmetic
// and comparison op strings ARE the catalog names ("add", "lt", …); neg/not/and/or pass a literal.
export function operatorCost(name: string): bigint {
  if (opCostOverrides.size === 0) return COSTS.operatorEval;
  return opCostOverrides.get(name) ?? COSTS.operatorEval;
}

// evalDecimalArith evaluates decimal arithmetic with PG's result-scale rules
// (spec/design/decimal.md §4), throwing 22003 at the cap and 22012 on a zero divisor/modulus.
export function evalDecimalArith(op: BinaryOp, a: Decimal, b: Decimal): Decimal {
  switch (op) {
    case "add":
      return a.add(b);
    case "sub":
      return a.sub(b);
    case "mul":
      return a.mul(b);
    case "div":
      return a.div(b);
    default: // "mod"
      return a.rem(b);
  }
}

// jsonGetVerbatim is a `json` accessor operator over a verbatim-text base (json.md §4,
// json-sql-functions.md §1): `-> ->>` take a key (text) or index (int), `#> #>>` a text[] path (a
// NULL element misses, PG). `-> #>` return the matched sub-text as json exactly as written; `->> #>>`
// render it as text (a string de-escaped, a JSON null → SQL NULL). An EMPTY `#>` path returns the
// whole document.
function jsonGetVerbatim(op: JsonGetOp, text: string, arg: Value): Value {
  const steps: VerbatimStep[] = [];
  if (op === "arrow" || op === "arrowText") {
    if (arg.kind === "text") steps.push({ key: arg.text, index: null });
    else if (arg.kind === "int") steps.push({ key: null, index: arg.int });
    else throw new Error("resolver guarantees a text/int arg for -> / ->>");
  } else {
    if (arg.kind !== "array") throw new Error("resolver guarantees a text[] arg for #> / #>>");
    for (const el of arg.elements) {
      if (el.kind === "null") return nullValue();
      if (el.kind !== "text") throw new Error("a text[] path has text/NULL elements");
      steps.push({ key: el.text, index: pathStepIndex(el.text) });
    }
  }
  // PG's get_worker lexes the WHOLE document with need_escapes, so a `\u0000` or an unpaired
  // surrogate anywhere in it raises, matched or not (json.md §4.2).
  checkJsonEscapes(text);
  const sub = steps.length === 0 ? verbatimWhole(text) : verbatimGet(text, steps);
  if (sub === null) return nullValue();
  if (op === "arrow" || op === "hashArrow") return jsonValue(sub);
  const t = verbatimToText(sub);
  return t === null ? nullValue() : textValue(t);
}

// Internal synchronous callers drive the same expression traversal. The explicit adapter is
// confined to this synchronous entry point; effectful callers must provide their subquery steps.
export function synchronousEvalEnv(env: EvalEnv): EvalEnv {
  if (env.runSubquerySteps !== undefined) return env;
  return {
    ...env,
    // biome-ignore lint/correctness/useYield: adapts the synchronous subquery callback to the shared generator interface.
    *runSubquerySteps(plan, outer) {
      return env.runSubquery(plan, outer);
    },
  };
}

export function evalExpr(e: RExpr, row: Row, env: EvalEnv, m: Meter): Value {
  const value = evalExprMaybeSteps(e, row, synchronousEvalEnv(env), m);
  return isPendingEval(value) ? runSync(value) : value;
}

export function evalFilter(e: RExpr, row: Row, env: EvalEnv, m: Meter): boolean {
  const value = evalFilterMaybeSteps(e, row, synchronousEvalEnv(env), m);
  return isPendingEval(value) ? runSync(value) : value;
}

export function passingBindings(
  exprs: RExpr[],
  names: string[],
  row: Row,
  env: EvalEnv,
  m: Meter,
): PassingVar[] {
  return runSync(passingBindingsSteps(exprs, names, row, synchronousEvalEnv(env), m));
}

export function* evalExpressionsSteps(
  exprs: readonly RExpr[],
  row: Row,
  env: EvalEnv,
  m: Meter,
): Steps<Value[]> {
  const values = evalExpressionsMaybeSteps(exprs, row, env, m);
  return isPendingEval(values) ? yield* values : values;
}

export function evalExpressionsMaybeSteps(
  exprs: readonly RExpr[],
  row: Row,
  env: EvalEnv,
  m: Meter,
): EvalResult<Value[]> {
  // Non-strict projection evaluation always returns its collected values, including NULLs.
  return collectOperands(exprs, row, env, m, false) as EvalResult<Value[]>;
}
