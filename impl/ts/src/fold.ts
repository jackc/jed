// Plan-time constant folding (spec/design/planner.md §3.7). A resolved expression's maximal closed
// subtrees — an admitted interior node whose every operand is already a constant — are evaluated
// once, when the expression is resolved, and replaced by the constant they produce. The boolean
// connectives additionally drop a constant operand whose value cannot change the result.
//
// The pass is results-identical and never raises: an evaluation that fails (an error, the fold
// meter's ceiling) leaves its subtree as written, so the error still surfaces only where execution
// reaches it. It reads no row, parameter, session setting, clock, entropy, or catalog state: the
// admitted node kinds and value domain below exclude every kernel that could.

import { Meter } from "./cost.ts";
import { EngineError } from "./errors.ts";
import { evalExpr } from "./eval.ts";
import { type EvalEnv, type RExpr, valueToRExpr } from "./executor.ts";
import { payloadBytes } from "./memsize.ts";
import { rank, type ScalarType } from "./types.ts";
import type { Value } from "./value.ts";

// FOLD_COST_LIMIT bounds one fold attempt's evaluation work (planner.md §3.7). An attempt that
// reaches it leaves its subtree unfolded.
const FOLD_COST_LIMIT = 10000n;

// foldConstants folds e and returns the folded expression. `env` evaluates a closed subtree: it
// binds no parameters and no outer rows.
export function foldConstants(e: RExpr, env: EvalEnv): RExpr {
  foldChildren(e, env);
  if (e.kind === "inList") return foldInList(e.operands, env);
  return foldNode(e, env);
}

// foldNode folds e itself, its children already folded.
function foldNode(e: RExpr, env: EvalEnv): RExpr {
  if (!foldAdmitted(e)) return e;
  if (foldOperandsConstant(e)) {
    let v: Value | null = null;
    const m = new Meter(FOLD_COST_LIMIT);
    // A prepared host call charges its prepare at its first evaluation (host_prepare.ts): a fold that
    // leaves the call as written gives that first evaluation back to execution.
    const prep = e.kind === "hostFunc" ? (e.info?.prep ?? null) : null;
    const charged = prep?.charged ?? false;
    try {
      v = evalExpr(e, [], env, m);
    } catch (err) {
      // Host code may raise anything; its raise is simply not folded and surfaces where execution
      // reaches it.
      if (!(err instanceof EngineError) && e.kind !== "hostFunc" && e.kind !== "compositeCast") {
        throw err;
      }
      v = null;
    }
    if (v !== null && !foldReservedScalar(m) && foldValueInDomain(v) && foldSizeOk(e, v)) {
      const c = valueToRExpr(v);
      return c.kind === "constInt" ? { ...c, ty: foldedIntType(e) } : c;
    }
    if (prep !== null) prep.charged = charged;
  }
  return pruneArms(foldConnective(e));
}

// foldedIntType is the type of an integer constant e folded to, where the node or its operands carry
// it. CASE, COALESCE and GREATEST / LEAST take the widest of their operands'.
function foldedIntType(e: RExpr): ScalarType | undefined {
  switch (e.kind) {
    case "cast":
      return e.target;
    case "neg":
    case "arith":
      return e.result;
    case "scalarFunc":
      return e.result ?? undefined;
    case "case":
      return widestIntType([...e.arms.map((arm) => arm.result), e.els]);
    case "coalesce":
    case "greatestLeast":
      return widestIntType(e.args);
    default:
      return undefined;
  }
}

function widestIntType(operands: RExpr[]): ScalarType | undefined {
  let widest: ScalarType | undefined;
  for (const o of operands) {
    if (o.kind !== "constInt" || o.ty === undefined) continue;
    if (widest === undefined || rank(o.ty) > rank(widest)) widest = o.ty;
  }
  return widest;
}

// foldChildren folds every child of e (bottom-up) in place. A subquery body is resolved — and
// folded — by its own planning; only its IN operand is walked here.
function foldChildren(e: RExpr, env: EvalEnv): void {
  const f = (x: RExpr): RExpr => foldConstants(x, env);
  switch (e.kind) {
    case "subquery":
    case "initPlan":
      if (e.lhs !== null) e.lhs = f(e.lhs);
      return;
    case "cast":
    case "arrayCast":
    case "compositeCast":
    case "rowFloat":
    case "domainCoerce":
    case "assignCoerce":
    case "hostTypmod":
    case "neg":
    case "not":
    case "isNull":
    case "isJson":
    case "isBool":
    case "jsonCtor":
      e.operand = f(e.operand);
      return;
    case "arith":
    case "compare":
    case "and":
    case "or":
    case "distinct":
    case "like":
    case "regex":
      e.lhs = f(e.lhs);
      e.rhs = f(e.rhs);
      return;
    case "inList":
      e.operands = e.operands.map(f);
      return;
    case "jsonGet":
    case "jsonHasKey":
    case "jsonDelete":
      e.base = f(e.base);
      e.arg = f(e.arg);
      return;
    case "jsonContains":
    case "jsonConcat":
      e.a = f(e.a);
      e.b = f(e.b);
      return;
    case "casing":
      e.arg = f(e.arg);
      return;
    case "atTimeZone":
      e.zone = f(e.zone);
      e.value = f(e.value);
      return;
    case "dateTrunc":
      e.unit = f(e.unit);
      e.value = f(e.value);
      if (e.zone) e.zone = f(e.zone);
      return;
    case "extract":
      e.value = f(e.value);
      return;
    case "dateConvert":
      e.inner = f(e.inner);
      return;
    case "case":
      e.arms = e.arms.map((arm) => ({ cond: f(arm.cond), result: f(arm.result) }));
      e.els = f(e.els);
      return;
    case "greatestLeast":
    case "coalesce":
    case "nullIf":
    case "scalarFunc":
    case "hostFunc":
    case "arrayFunc":
    case "regexFunc":
    case "enumFunc":
    case "rangeFunc":
    case "rangeCtor":
    case "rangeOp":
    case "rangeSetOp":
    case "variadic":
    case "jsonBuild":
    case "jsonSetInsert":
    case "jsonObjectFromArrays":
    case "jsonImage":
    case "jsonPathFn":
    case "jsonSqlFn":
      e.args = e.args.map(f);
      return;
    case "row":
      e.fields = e.fields.map(f);
      return;
    case "array":
      e.elements = e.elements.map(f);
      return;
    case "field":
      e.base = f(e.base);
      return;
    case "subscript":
      e.base = f(e.base);
      e.subscripts = e.subscripts.map((s) =>
        s.isSlice
          ? {
              isSlice: true,
              lower: s.lower === null ? null : f(s.lower),
              upper: s.upper === null ? null : f(s.upper),
            }
          : { isSlice: false, index: f(s.index) },
      );
      return;
    case "inValues":
      e.lhs = f(e.lhs);
      return;
    case "quantified":
      e.lhs = f(e.lhs);
      e.array = f(e.array);
      return;
    case "widthBucketArray":
      e.operand = f(e.operand);
      e.thresholds = f(e.thresholds);
      return;
    default:
      return; // leaves: column, outerColumn, param, const*, dateClock
  }
}

// foldInList folds an `inList` (its operands already folded) exactly as its left-deep OR chain
// folds bottom-up (cost.md §7f). While the folded prefix is a single operand, the next chain node
// `prefix OR o` is folded as an `or` is — evaluated when both are constants, else reduced by
// foldConnective. Once the prefix is a chain it is no constant, so a node only drops a FALSE right
// operand. A list left with one operand becomes it.
function foldInList(operands: RExpr[], env: EvalEnv): RExpr {
  const acc: RExpr[] = [operands[0]!];
  for (let i = 1; i < operands.length; i++) {
    const r = operands[i]!;
    if (acc.length === 1) {
      const node = foldNode({ kind: "or", lhs: acc.pop()!, rhs: r }, env);
      if (node.kind === "or") acc.push(node.lhs, node.rhs);
      else acc.push(node);
    } else if (!(r.kind === "constBool" && !r.value)) {
      acc.push(r);
    }
  }
  return acc.length === 1 ? acc[0]! : { kind: "inList", operands: acc };
}

// foldConnective drops a constant operand of AND/OR that cannot change the value (planner.md §3.7):
// a left operand that decides the connective replaces it (the right operand is never evaluated, at
// run time either); a left operand that does not decide it leaves the right operand; a right
// operand that is the identity leaves the left. Each is exact under three-valued logic.
function foldConnective(e: RExpr): RExpr {
  if (e.kind !== "and" && e.kind !== "or") return e;
  const decides = e.kind === "or"; // TRUE decides OR, FALSE decides AND
  if (e.lhs.kind === "constBool") {
    return e.lhs.value === decides ? { kind: "constBool", value: decides } : e.rhs;
  }
  if (e.rhs.kind === "constBool" && e.rhs.value !== decides) return e.lhs;
  return e;
}

// pruneArms prunes a CASE's or COALESCE's constant arms (planner.md §3.7), its operands already
// folded. CASE drops each arm whose condition is a constant FALSE or NULL; the first arm whose
// condition is a constant TRUE ends it, its result becoming the ELSE. COALESCE drops each constant
// NULL argument; the first non-NULL constant ends it. A CASE left with no arm becomes its ELSE, a
// COALESCE left with one argument becomes it and with none becomes NULL. A node whose type is
// decimal is left as written: it widens integer results, which its bare result would not.
function pruneArms(e: RExpr): RExpr {
  if (e.kind === "case" && !e.coerceDecimal) {
    const kept: { cond: RExpr; result: RExpr }[] = [];
    let els = e.els;
    for (const arm of e.arms) {
      const c = arm.cond;
      if (c.kind === "constNull" || (c.kind === "constBool" && !c.value)) continue;
      if (c.kind === "constBool" && c.value) {
        els = arm.result;
        break;
      }
      kept.push(arm);
    }
    if (kept.length === 0) return els;
    return { kind: "case", arms: kept, els, coerceDecimal: false };
  }
  if (e.kind === "coalesce" && !e.coerceDecimal) {
    const kept: RExpr[] = [];
    for (const a of e.args) {
      if (a.kind === "constNull") continue;
      kept.push(a);
      if (foldConstant(a)) break;
    }
    if (kept.length === 0) return { kind: "constNull" };
    if (kept.length === 1) return kept[0]!;
    return { kind: "coalesce", args: kept, coerceDecimal: false };
  }
  return e;
}

// foldAdmitted is the admitted interior node set (planner.md §3.7).
function foldAdmitted(e: RExpr): boolean {
  switch (e.kind) {
    case "cast":
    case "neg":
    case "not":
    case "arith":
    case "compare":
    case "and":
    case "or":
    case "isNull":
    case "distinct":
    case "case":
    case "coalesce":
    case "greatestLeast":
    case "array":
    case "like":
    case "casing":
      return true;
    case "scalarFunc":
    case "arrayFunc":
    case "variadic":
    case "widthBucketArray":
    case "dateTrunc":
      // A built-in function call whose registration is immutable (builtin-registration.md D7),
      // recorded at resolve; an array operator's "arrayFunc" never is.
      return e.immutableCall === true;
    case "hostFunc": {
      // A host function, host operator or registered host cast whose function is declared
      // immutable (planner.md §3.7, layout-classes.md §4).
      // A set-returning or window function's call is never a value (host_srf.ts, host_window.ts).
      return e.fn.volatility === "immutable" && e.fn.scalar();
    }
    case "compositeCast":
      return hostIOCast(e);
    case "hostTypmod":
      // A host type's typmod coercion: typmod_apply is pure (host-types.md §2.5), and so is a typmod
      // input unless it reads the session (§5.1).
      return !e.entry.typmodReadsSession;
    default:
      return false;
  }
}

// hostIOCast reports whether e is a host type's I/O cast (host-types.md §5.1): text → host runs the
// type's input, host → text its output; both immutable.
function hostIOCast(e: RExpr & { kind: "compositeCast" }): boolean {
  // text → host runs the input, STABLE when it reads the session (host-types.md §5.1).
  if (e.to !== null) {
    return e.to.kind === "scalar" && e.to.host !== undefined && !e.to.host.stableInput();
  }
  return e.operand.kind === "constHost";
}

// foldReservedScalar reports whether a fold evaluation reserved against the scalar-byte allowance
// (memory.md §3, max_scalar_bytes): an amplifying kernel (repeat, lpad, replace, a decimal
// transcendental, …). Such an evaluation is not folded: the allowance is a session setting, so its
// 54P04 must surface where execution reaches the call, under the session that runs it
// (planner.md §3.7).
function foldReservedScalar(m: Meter): boolean {
  return m.scalarBytes.used > 0n;
}

// FOLD_MAX_CALL_BYTES is the largest folded function-call value (planner.md §3.7), in payload bytes.
const FOLD_MAX_CALL_BYTES = 1024;

// foldSizeOk is the output-size bound on a folded function call (planner.md §3.7): a built-in
// call (|| included), and a host call or I/O cast (host code; a host value's payload is its body).
function foldSizeOk(e: RExpr, v: Value): boolean {
  switch (e.kind) {
    case "scalarFunc":
    case "casing":
    case "arrayFunc":
    case "variadic":
    case "widthBucketArray":
    case "dateTrunc":
    case "hostFunc":
    case "compositeCast":
    case "hostTypmod":
      return payloadBytes(v) <= FOLD_MAX_CALL_BYTES;
    default:
      return true;
  }
}

// foldOperandsConstant reports whether every operand of an admitted node is a constant in the fold
// value domain.
function foldOperandsConstant(e: RExpr): boolean {
  // Comparing or subtracting two resolved instants reads only their UTC microseconds.
  // Keep every other use of timestamptz outside the fold domain (planner.md §3.7).
  if (
    (e.kind === "compare" || e.kind === "distinct" || (e.kind === "arith" && e.op === "sub")) &&
    e.lhs.kind === "constTimestamptz" &&
    e.rhs.kind === "constTimestamptz"
  )
    return true;
  switch (e.kind) {
    case "cast":
      // Text → timestamp / interval parses the clock-relative specials (date.md §6).
      return (
        foldConstant(e.operand) &&
        !(
          (e.operand.kind === "constText" || e.operand.kind === "constBpchar") &&
          (e.target === "intervalcarrier" || e.to?.valueKind === "timestamp")
        )
      );
    case "neg":
    case "not":
    case "isNull":
      return foldConstant(e.operand);
    case "arith":
    case "compare":
    case "and":
    case "or":
    case "distinct":
      return foldConstant(e.lhs) && foldConstant(e.rhs);
    case "case":
      return (
        e.arms.every((arm) => foldConstant(arm.cond) && foldConstant(arm.result)) &&
        foldConstant(e.els)
      );
    case "coalesce":
    case "greatestLeast":
      return e.args.every(foldConstant);
    case "array":
      return e.elements.every(foldConstant);
    case "like":
      return foldConstant(e.lhs) && foldConstant(e.rhs);
    case "scalarFunc":
    case "hostFunc":
    case "arrayFunc":
    case "variadic":
      return e.args.every(foldConstant);
    case "widthBucketArray":
      return foldConstant(e.operand) && foldConstant(e.thresholds);
    case "dateTrunc":
      return (
        foldConstant(e.unit) && foldConstant(e.value) && (e.zone === null || foldConstant(e.zone))
      );
    case "compositeCast":
    case "hostTypmod":
      return foldConstant(e.operand);
    case "casing":
      return foldConstant(e.arg);
    default:
      return false;
  }
}

// foldConstant reports whether e is a constant node in the fold value domain.
function foldConstant(e: RExpr): boolean {
  switch (e.kind) {
    case "constNull":
    case "constInt":
    case "constBool":
    case "constText":
    case "constBpchar":
    case "constDecimal":
    case "constFloat":
    case "constDate":
    case "constTimestamp":
    case "constInterval":
      return true;
    case "constHost":
      // A constant of a host type naming timestamptz_io is out, as a timestamptz constant is.
      return e.value.entry?.zoneOutput !== true;
    case "constArray":
      return foldValueInDomain(e.value);
    default:
      return false;
  }
}

// foldValueInDomain is the fold value domain (planner.md §3.7): NULL, the integers, decimal,
// f32/f64, boolean, text, bytea, date, timestamp, interval, a host value (uuid's and bytea's among them), and
// arrays of those.
// timestamptz is out: nearly every operation over it reads the session time zone. So is a value of a
// host type naming timestamptz_io, whose render reads the zone as timestamptz's does (STABLE;
// builtin-registration.md §7 step 6c item 6c).
function foldValueInDomain(v: Value): boolean {
  switch (v.kind) {
    case "null":
    case "int":
    case "bool":
    case "text":
    case "decimal":
    case "f32":
    case "f64":
    case "date":
    case "timestamp":
    case "interval":
      return true;
    case "host":
      return v.entry?.zoneOutput !== true;
    case "array":
      return v.elements.every((el) => el.kind !== "array" && foldValueInDomain(el));
    default:
      return false;
  }
}
