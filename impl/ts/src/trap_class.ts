// The planner's safe-conjunct gate (spec/design/planner.md §3.5) and the widened set-operation arm
// rewrite (§3.6). Which casts and functions cannot trap is catalog data (functions.md §15):
// casts.toml and catalog.toml classify them, and the codegen emits NON_TRAPPING_CASTS and the
// operators' traps / preservesEquality fields. A host function, operator or registered cast declares
// the same two facts on its function (HostFunctionSpec.traps / preservesEquality;
// builtin-registration.md §3.3 item 1, D2), recorded on its call node at resolve. This module only
// reads that data.

import type { QueryPlan, RExpr, ResolvedType } from "./executor.ts";
import type { HostFuncEntry } from "./extension.ts";
import {
  estimatorIsNull,
  estimatorLiteral,
  estimatorValue,
  resolvedTypeEqual,
} from "./executor.ts";
import { NON_TRAPPING_CASTS } from "./operators.ts";
import { builtinTier } from "./reserved_tier.ts";
import { compileRegex, compileSimilar, similarToEscape } from "./regex.ts";
import type { ScalarType } from "./types.ts";
import { isInteger } from "./types.ts";

// TrapClass is the trap classification of a cast or function (functions.md §15): "may" raises (the
// default, for anything unclassified); "none" raises nothing and gives equal results for equal
// arguments; "lossy" raises nothing but may separate equal arguments (a decimal or float render:
// 1.5 = 1.50, -0 = 0).
export type TrapClass = "may" | "none" | "lossy";

function trapClassOf(preservesEquality: boolean): TrapClass {
  return preservesEquality ? "none" : "lossy";
}

// resolvedScalarName is the casts.toml name of a scalar resolved type (null for anything else).
function resolvedScalarName(t: ResolvedType): string | null {
  switch (t.kind) {
    case "int":
    case "float":
      return t.ty;
    case "decimal":
      return "decimal";
    case "bool":
      return "boolean";
    case "text":
      return "text";
    case "bpchar":
      return "bpchar";
    case "host":
      // A non-role built-in's name (uuid); null for a host-registered type (host-types.md §2.2).
      return t.t.preloaded() ? t.t.name : null;
    default:
      return null;
  }
}

// castTrapClass classifies a cast from a value of type from to target (casts.toml). A numeric(p,s)
// typmod can overflow, so such a cast may trap whatever its row says.
export function castTrapClass(from: ResolvedType, target: ScalarType, typmod: unknown): TrapClass {
  if (typmod !== null && typmod !== undefined) return "may";
  if (from.kind === "host" && !from.t.preloaded() && (target === "text" || target === "bpchar")) {
    // A host type's output cannot fail and renders equal values equally (host-types.md §2), so
    // its text casts classify as a preloaded type's do (layout-classes.md §13.1).
    return "none";
  }
  const name = resolvedScalarName(from);
  if (name === null) return "may";
  const row = NON_TRAPPING_CASTS.find((c) => c.from === name && c.to === target);
  return row === undefined ? "may" : trapClassOf(row.preservesEquality);
}

// hostTrapClass is a host function's declared trap classification (builtin-registration.md §3.3
// item 1): "may" unless it declares traps = false (the default may trap), then by its declared
// preservesEquality. A volatile function is "may" whatever it declares: moving a call changes how
// many times it runs, and a built-in classified traps = false is immutable by definition
// (functions.md §15). Its use as a host operator or registered cast is the same call node.
export function hostTrapClass(f: HostFuncEntry): TrapClass {
  if (f.traps || f.volatility === "volatile") return "may";
  return trapClassOf(f.preservesEquality);
}

// FUNCTION_TRAPS maps each catalog function name to its (name-level) trap classification, read once
// from the process-wide built-in registry (builtin-registration.md §2).
const FUNCTION_TRAPS: ReadonlyMap<string, TrapClass> = (() => {
  const m = new Map<string, TrapClass>();
  for (const op of builtinTier().operators) {
    if (op.kind !== "function") continue;
    let c: TrapClass = op.traps ? "may" : trapClassOf(op.preservesEquality);
    // verify.rb forbids disagreeing overloads; stay conservative regardless.
    const prev = m.get(op.name);
    if (prev !== undefined && prev !== c) c = "may";
    m.set(op.name, c);
  }
  return m;
})();

// nodeTrapClass is a value node's own trap classification, ignoring its children: "none" for a
// column, parameter, or literal; the cast's recorded class; a function's catalog class (looked up by
// its catalog name — the classification is name-level); a host call's declared class, recorded at
// resolve.
function nodeTrapClass(e: RExpr): TrapClass {
  switch (e.kind) {
    case "column":
    case "param":
      return "none";
    case "hostFunc":
      return e.trap;
    case "cast":
      return e.trap ?? "may";
    case "compositeCast":
      // A composite cast records "none" only for host → text (resolve.ts castToText); every other
      // one may trap.
      return e.trap ?? "may";
    case "scalarFunc":
      if (e.func === "substr" && substringLengthProven(e.args)) return "none";
      return FUNCTION_TRAPS.get(e.func) ?? "may";
    case "regexFunc":
      return e.func === "like" && regexLikeProven(e) ? "none" : "may";
    case "casing":
      return FUNCTION_TRAPS.get(e.upper ? "upper" : "lower") ?? "may";
    case "arith":
      // Integer / and % trap only on a zero divisor (22012) and on MIN / -1 (22003): a plan-time
      // divisor outside {0, -1} (or NULL, which yields NULL) proves neither can happen.
      return (e.op === "div" || e.op === "mod") &&
        isInteger(e.result) &&
        integerDivisorProven(e.rhs)
        ? "none"
        : "may";
    default:
      return estimatorLiteral(e) ? "none" : "may";
  }
}

// integerDivisorProven is the plan-time integer divisor proof (planner.md §3.5): the divisor is a
// plan-time literal (read through the custom-plan frame for a parameter) that is NULL or an integer
// outside {0, -1}.
function integerDivisorProven(d: RExpr): boolean {
  if (!estimatorLiteral(d)) return false;
  if (estimatorIsNull(d)) return true;
  const v = estimatorValue(d);
  return v !== null && v.kind === "constInt" && v.value !== 0n && v.value !== -1n;
}

// Both the text and bytea windows trap only on a negative length.
function substringLengthProven(args: RExpr[]): boolean {
  if (args.length === 2) return true;
  const n = estimatorValue(args[2]!);
  return n?.kind === "constNull" || (n?.kind === "constInt" && n.value >= 0n);
}

// regexp_like is strict. Its only accepted flag is i (including repeats), and
// the case-insensitive proof needs a program compiled under the actual Environment.
function regexLikeProven(e: RExpr & { kind: "regexFunc" }): boolean {
  const p = e.args[1]!;
  let insensitive = false;
  if (e.args.length === 3) {
    const f = estimatorValue(e.args[2]!);
    if (f === null) return false;
    if (f.kind === "constNull" || estimatorIsNull(p)) return true;
    if (f.kind !== "constText") return false;
    for (const c of f.value) if (c !== "i") return false;
    insensitive = f.value !== "";
  }
  return regexPatternProven(e.program !== null, p, insensitive, false);
}

// SIMILAR TO with a bound pattern or ESCAPE retains its translation call.
// Only literal operands qualify. Check both the translation and the dot-all
// program without replacing either operation in the execution tree.
function similarTranslationProven(args: RExpr[]): boolean {
  const p = estimatorValue(args[0]!);
  const escapeArg = args.length === 2 ? estimatorValue(args[1]!) : undefined;
  if (p === null || escapeArg === null) return false;
  if (p.kind === "constNull" || escapeArg?.kind === "constNull") return true;
  if (p.kind !== "constText" || (escapeArg !== undefined && escapeArg.kind !== "constText"))
    return false;
  try {
    compileSimilar(similarToEscape(p.value, escapeArg?.value));
    return true;
  } catch {
    return false;
  }
}

// regexPatternProven is the plan-time regex pattern proof (planner.md §3.5): a match traps only when
// its pattern fails to compile (2201B, 54001). A constant pattern was compiled at resolve
// (precompiled); a case-sensitive parameter pattern is compiled from its value read through the
// custom-plan frame; a NULL pattern yields NULL without compiling. A ~* parameter pattern is never
// proven (its case fold reads the Environment's casing table, which can change which patterns
// compile).
export function regexPatternProven(
  precompiled: boolean,
  p: RExpr,
  insensitive: boolean,
  similar: boolean,
): boolean {
  if (precompiled) return p.kind === "constText";
  if (similar && p.kind === "scalarFunc" && p.func === "similar_to_escape")
    return similarTranslationProven(p.args);
  if (!estimatorLiteral(p)) return false;
  if (estimatorIsNull(p)) return true;
  if (insensitive) return false;
  const v = estimatorValue(p);
  if (v === null || v.kind !== "constText") return false;
  try {
    if (similar) compileSimilar(v.value);
    else compileRegex(v.value);
    return true;
  } catch {
    return false;
  }
}

// valueChildren is a classified value node's children (the only node kinds nonTrapping admits).
function valueChildren(e: RExpr): RExpr[] {
  switch (e.kind) {
    case "cast":
    case "compositeCast":
      return [e.operand];
    case "arith":
      return [e.lhs, e.rhs];
    case "scalarFunc":
    case "regexFunc":
    case "hostFunc":
      return e.args;
    case "casing":
      return [e.arg];
    default:
      return [];
  }
}

// nonTrapping reports whether a value expression can raise no error (planner.md §3.5): a column,
// literal, or parameter, or a classified cast or function call over non-trapping arguments.
export function nonTrapping(e: RExpr): boolean {
  return nodeTrapClass(e) !== "may" && valueChildren(e).every(nonTrapping);
}

// conjunctLossy reports whether a pushdown-safe conjunct contains a cast or function — built-in or
// host — that may give different results for equal values, which keeps it out of bodies that match
// rows (planner.md §3.2). Only the gate's node kinds reach it.
export function conjunctLossy(e: RExpr): boolean {
  switch (e.kind) {
    case "and":
    case "or":
    case "compare":
    case "distinct":
    case "like":
    case "regex":
    case "arith":
      return conjunctLossy(e.lhs) || conjunctLossy(e.rhs);
    case "inList":
      return e.operands.some(conjunctLossy);
    case "not":
    case "isNull":
      return conjunctLossy(e.operand);
    case "regexFunc":
      // A proven regexp_like preserves equality. Check the operands without
      // compiling its pattern a second time for this test.
      return e.args.some(conjunctLossy);
    case "cast":
    case "compositeCast":
    case "scalarFunc":
    case "hostFunc":
    case "casing":
      return nodeTrapClass(e) === "lossy" || valueChildren(e).some(conjunctLossy);
    default:
      return false;
  }
}

// likePatternProven is the plan-time LIKE pattern proof (planner.md §3.5): the pattern is a
// plan-time literal (a literal, or a parameter read through the custom-plan frame) that is NULL or
// text whose escape characters all pair, so the matcher can never raise 22025.
export function likePatternProven(p: RExpr): boolean {
  if (!estimatorLiteral(p)) return false;
  if (estimatorIsNull(p)) return true;
  const v = estimatorValue(p);
  return v !== null && v.kind === "constText" && likePatternWellFormed(v.value);
}

// likePatternWellFormed reports whether every `\` in a LIKE pattern, read left to right in pairs, is
// followed by another character — the only condition under which likeMatch raises 22025.
function likePatternWellFormed(pattern: string): boolean {
  const p = Array.from(pattern);
  for (let i = 0; i < p.length; i++) {
    if (p[i] === "\\") {
      if (i + 1 >= p.length) return false;
      i++;
    }
  }
  return true;
}

// armWidening decides how a set-operation arm column of type leaf reaches the unified output type
// want (planner.md §3.6): "noop" with no value change, a widening-cast target, or null (not at all).
export function armWidening(leaf: ResolvedType, want: ResolvedType): "noop" | ScalarType | null {
  if (valueNoOpWidening(leaf, want)) return "noop";
  if (leaf.kind === "int" && want.kind === "decimal") return "decimal";
  if (leaf.kind === "float" && leaf.ty === "f32" && want.kind === "float" && want.ty === "f64") {
    return "f64";
  }
  return null;
}

// valueNoOpWidening reports whether the set operation's conversion from leaf to want leaves every
// value unchanged: the same type, integer widths (alone or inside arrays and anonymous records), or
// a NULL-typed column.
function valueNoOpWidening(leaf: ResolvedType, want: ResolvedType): boolean {
  if (resolvedTypeEqual(leaf, want) || leaf.kind === "null") return true;
  if (leaf.kind === "int" && want.kind === "int") return true;
  if (leaf.kind === "array" && want.kind === "array")
    return valueNoOpWidening(leaf.elem, want.elem);
  if (
    leaf.kind === "composite" &&
    want.kind === "composite" &&
    leaf.name === null &&
    want.name === null
  ) {
    return (
      leaf.fields.length === want.fields.length &&
      leaf.fields.every((f, i) => valueNoOpWidening(f.type, want.fields[i]!.type))
    );
  }
  return false;
}

// nonMatchingBody reports whether a body never matches rows by value (planner.md §3.2): every
// SELECT is ungrouped with no DISTINCT and no window function, combined only by UNION ALL. A lossy
// conjunct may move only into such a body.
export function nonMatchingBody(q: QueryPlan): boolean {
  switch (q.kind) {
    case "select":
      return !q.isAgg && !q.distinct && q.distinctOn === 0 && !q.hasWindow;
    case "setOp":
      return q.op === "union" && q.all && nonMatchingBody(q.lhs) && nonMatchingBody(q.rhs);
    default:
      return false;
  }
}
