// A host type among other types (spec/design/host-types.md §2.4, §5.2, §5.3, §6.2) — mirrors
// impl/go/host_unify.go and the category helpers of impl/go/layout.go and resolve_func.go.
//
// Unifying a host type with other types (§5.3): where a host-registered type is among the inputs of
// CASE, COALESCE, GREATEST/LEAST, ARRAY[…], a VALUES column or a set-operation column, PostgreSQL's
// select_common_type over categories (§2.4) and implicit casts replaces jed's built-in rule. Two array
// types of different element types among the inputs take the same scan, with the built-in rule over
// their element types (types.md §4). With neither among the inputs the built-in rule runs unchanged.

import type { Expr, QueryExpr, SetOpKind } from "./ast.ts";
import type { Meter } from "./cost.ts";
import { EngineError, engineError, positionedAt } from "./errors.ts";
import {
  commonArrayType,
  commonType,
  exprLocation,
  isAnonymousRecord,
  outputColumnIsStringLiteral,
  outputColumnLocation,
  outputColumnUnknownItem,
  setopName,
  unifySetopColumn,
  unifyWidens,
} from "./eval_ops.ts";
import { HostValueRun } from "./host_batch.ts";
import {
  type AggCtx,
  type EvalEnv,
  evalExpr,
  familyMatches,
  familyParamType,
  isAggregateName,
  type RExpr,
  type ResolvedType,
  resolvedToScalar,
  resolvedTypeEqual,
} from "./executor.ts";
import type { HostFunctions } from "./extension.ts";
import {
  type HostCastEntry,
  type HostSig,
  type HostTypeEntry,
  parseHost,
  sigEqual,
  sigIsHost,
} from "./host_type.ts";
import {
  hostCallElements,
  hostCastNode,
  hostLiteralConst,
  hostRegistryOf,
  noteHostCall,
  sigColType,
  sigOfResolved,
  sigResolved,
} from "./host_resolve.ts";
import {
  adaptStringLiteralToContainer,
  ctxOf,
  isAdaptableOperand,
  unifyArrayElementTypes,
} from "./kernels.ts";
import { scalarLayout } from "./layout.ts";
import type { ReservedTier } from "./reserved_tier.ts";
import { bpcharToText, markProbe, resolve, rewindProbe } from "./resolve.ts";
import { type ParamTypes, rtName, type Scope } from "./scope.ts";
import { typeError } from "./store.ts";
import type { ScalarType } from "./types.ts";
import type { Value } from "./value.ts";

// ---- categories (host-types.md §2.4) ---------------------------------------------------------

// CatPair is one type's or slot's (category, preferred) pair (host-types.md §2.4).
export type CatPair = { cat: string; pref: boolean };

// typeCategory is a type's PostgreSQL category and preferred flag (host-types.md §2.4): a host
// type's registration, a built-in scalar's scalars.toml pair, "A" for an array, "C" for a composite
// or record, "E" for an enum, "R" for a range, and "X" (unknown) for a bare NULL. A domain is erased
// to its base by resolution, so it answers as its base, as PostgreSQL's select_common_type reads a
// domain. Read only where a host type takes part (§5.3, §6.2).
export function typeCategory(t: ResolvedType): CatPair {
  switch (t.kind) {
    case "null":
      return { cat: "X", pref: false };
    case "host":
      return { cat: t.t.category, pref: t.t.preferred };
    case "array":
      return { cat: "A", pref: false };
    case "composite":
      return { cat: "C", pref: false };
    case "enum":
      return { cat: "E", pref: false };
    case "range":
      return { cat: "R", pref: false };
    case "json":
    case "jsonb":
    case "jsonpath":
      return scalarCategory(t.kind);
  }
  const st = resolvedToScalar(t);
  return st === null ? { cat: "U", pref: false } : scalarCategory(st);
}

// scalarCategory is a built-in scalar's (category, preferred) pair from its layout row.
export function scalarCategory(st: ScalarType): CatPair {
  const row = scalarLayout(st);
  return row === undefined ? { cat: "U", pref: false } : { cat: row.category, pref: row.preferred };
}

// sigCategory is a host signature type's (category, preferred) pair.
export function sigCategory(t: HostSig): CatPair {
  return sigIsHost(t) ? { cat: t.category, pref: t.preferred } : scalarCategory(t);
}

// familyCategory is a catalog family's (category, preferred) pair: a polymorphic family is a
// pseudo-type (PostgreSQL's category P), any other family its default member type's pair.
export function familyCategory(fam: string): CatPair {
  if (fam.startsWith("any")) return { cat: "P", pref: false };
  const st = familyParamType(fam);
  return st === null ? { cat: "U", pref: false } : scalarCategory(st);
}

// ---- unknown arguments among host candidates (host-types.md §6.2) ----------------------------

// pickHostUnknownCandidate is PostgreSQL's func_select_candidate unknown-position rule over host
// candidates' slots as (category, preferred) pairs (host-types.md §6.2; sigPairs for a concrete
// candidate, slotPairs for a generic one), with extra the slots of built-in candidates that
// take part too (a host operator's symbol's built-in rows, when every operand is unknown): at each
// unknown position the category is S when any candidate's slot there is a string type, else the one
// category every slot there shares (a conflict is ambiguous); candidates whose slot there is of
// another category are dropped, and when some slot there is a preferred type, so are those whose slot
// is not. It returns the index of the one host candidate left, or -1 when the call is ambiguous
// (42725) — a built-in candidate left included, which jed's built-in resolution has already
// declined.
export function pickHostUnknownCandidate(
  candidates: readonly CatPair[][],
  unknown: readonly boolean[],
  extra: readonly CatPair[][],
): number {
  if (candidates.length === 1 && extra.length === 0) return 0;
  const k = pickCategoryCandidate([...candidates, ...extra], unknown);
  return k >= candidates.length ? -1 : k;
}

// pickCategoryCandidate is func_select_candidate's unknown-position narrowing over each candidate's
// slot categories (pickHostUnknownCandidate): the index of the one candidate left, or -1.
export function pickCategoryCandidate(
  candidates: readonly (readonly CatPair[])[],
  unknown: readonly boolean[],
): number {
  const category: string[] = unknown.map(() => "");
  const preferred: boolean[] = unknown.map(() => false);
  for (let i = 0; i < unknown.length; i++) {
    if (!unknown[i]) continue;
    let conflict = false;
    for (let k = 0; k < candidates.length; k++) {
      const c = candidates[k]![i]!;
      if (k === 0) {
        category[i] = c.cat;
        preferred[i] = c.pref;
      } else if (c.cat === category[i]) {
        preferred[i] = preferred[i]! || c.pref;
      } else if (c.cat === "S") {
        // The string category always wins when a candidate offers it.
        category[i] = c.cat;
        preferred[i] = c.pref;
      } else {
        conflict = true;
      }
    }
    if (conflict && category[i] !== "S") return -1;
  }
  let kept = -1;
  for (let k = 0; k < candidates.length; k++) {
    const c = candidates[k]!;
    let keep = true;
    for (let i = 0; i < unknown.length; i++) {
      if (unknown[i] && (c[i]!.cat !== category[i] || (preferred[i] && !c[i]!.pref))) {
        keep = false;
        break;
      }
    }
    if (keep) {
      if (kept >= 0) return -1;
      kept = k;
    }
  }
  return kept;
}

// builtinOperatorSlots is the slot categories of the built-in binary operators spelled symbol, the
// candidates PostgreSQL weighs beside a host operator's when every operand is unknown-typed, read
// from reserved tier t.
export function builtinOperatorSlots(t: ReservedTier, symbol: string): CatPair[][] {
  const out: CatPair[][] = [];
  for (const o of t.symbolRows(symbol)) {
    if (o.argFamilies.length !== 2) continue;
    out.push(o.argFamilies.map(familyCategory));
  }
  return out;
}

// ---- unification (host-types.md §5.3) --------------------------------------------------------

// BuiltinUnify is a form's built-in pairwise rule (commonType, or the array-element rule), which
// answers "an implicit cast reaches Y from X" for two built-in types; null when they do not unify.
export type BuiltinUnify = (a: ResolvedType, b: ResolvedType) => ResolvedType | null;

// arrayElementPair is the ARRAY[…] constructor's built-in rule over one pair.
export function arrayElementPair(a: ResolvedType, b: ResolvedType): ResolvedType | null {
  try {
    return unifyArrayElementTypes([a, b]);
  } catch (err) {
    if (err instanceof EngineError) return null;
    throw err;
  }
}

// isHostRegistered reports a host-registered type (not a preloaded one, which is a built-in type).
export function isHostRegistered(t: ResolvedType): t is { kind: "host"; t: HostTypeEntry } {
  return t.kind === "host" && !t.t.preloaded();
}

// isHostArray reports an array whose element type is host-registered, which counts as a host type
// among a common-type site's inputs (§5.3 "Arrays of host types").
export function isHostArray(t: ResolvedType): t is { kind: "array"; elem: ResolvedType } {
  return t.kind === "array" && isHostRegistered(t.elem);
}

// withArrayRule is a form's built-in pairwise rule with two array types unified by commonArrayType.
function withArrayRule(builtin: BuiltinUnify): BuiltinUnify {
  return (a, b) => {
    if (a.kind === "array" && b.kind === "array") return commonArrayType(a, b);
    return builtin(a, b);
  };
}

// arraysDiffer reports two array types of different element types among the inputs types that are
// not bare string literals (literal, null for none): they unify by PostgreSQL's scan, where both are
// of category A and an input whose elements do not convert is 42846 (types.md §4). An array of
// anonymous records takes no part: it keeps the record rule and its 42804 (grammar.md §25).
function arraysDiffer(types: readonly ResolvedType[], literal: readonly boolean[] | null): boolean {
  let first: ResolvedType | null = null;
  for (let i = 0; i < types.length; i++) {
    const t = types[i]!;
    if (literal?.[i] || t.kind !== "array" || isAnonymousRecord(t.elem)) continue;
    if (first === null) first = t;
    else if (!resolvedTypeEqual(first, t)) return true;
  }
  return false;
}

// selectCommonApplies reports whether PostgreSQL's select_common_type scan (selectHostCommonType)
// decides the common type of the inputs types: §5.3 applies, or two array types differ.
function selectCommonApplies(
  types: readonly ResolvedType[],
  literal: readonly boolean[] | null,
): boolean {
  return hostUnifyApplies(types, literal) || arraysDiffer(types, literal);
}

// hostUnifyApplies reports whether §5.3 decides the common type of the inputs types: a
// host-registered type or an array of one is among the inputs that are neither a bare NULL nor a
// bare string literal (literal marks those, null for none), and they are not all one type or a
// literal is to adapt.
export function hostUnifyApplies(
  types: readonly ResolvedType[],
  literal: readonly boolean[] | null,
): boolean {
  let host = false;
  let mixed = false;
  let lit = false;
  let first: ResolvedType | null = null;
  for (let i = 0; i < types.length; i++) {
    if (literal?.[i]) {
      lit = true;
      continue;
    }
    const t = types[i]!;
    if (t.kind === "null") continue;
    host = host || isHostRegistered(t) || isHostArray(t);
    if (first === null) first = t;
    else if (!resolvedTypeEqual(first, t)) mixed = true;
  }
  return host && (mixed || lit);
}

// hostReaches reports whether an implicit cast reaches y from x (§5.3): x is y, a registered
// implicit cast x → y, or, for two built-in types, the form's built-in rule unifying them as y. Two
// arrays, one of a host-registered element type, are reached as their element types are
// (PostgreSQL's array coercion, §5.3 "Arrays of host types").
function hostReaches(
  reg: HostFunctions | null,
  x: ResolvedType,
  y: ResolvedType,
  builtin: BuiltinUnify,
): boolean {
  if (resolvedTypeEqual(x, y)) return true;
  // Arrays of one element type were x is y above, so no cast is no reach.
  const ac = hostArrayElemCast(reg, x, y);
  if (ac !== undefined) return ac !== null;
  if (!isHostRegistered(x) && !isHostRegistered(y)) {
    const u = builtin(x, y);
    if (u !== null && resolvedTypeEqual(u, y)) return true;
    const v = builtin(y, x);
    return v !== null && resolvedTypeEqual(v, y);
  }
  return hostImplicitCast(reg, x, y) !== null;
}

// hostImplicitCast is the registered implicit cast from x to y, or null.
export function hostImplicitCast(
  reg: HostFunctions | null,
  x: ResolvedType,
  y: ResolvedType,
): HostCastEntry | null {
  if (reg === null) return null;
  const xs = sigOfResolved(x);
  const ys = sigOfResolved(y);
  if (xs === null || ys === null) return null;
  return reg.implicitCast(xs, ys);
}

// hostArrayElemCast is the registered implicit cast converting the elements of an array of type x
// to those of type y, when both are arrays and either's element type is host-registered; null when
// none is registered or the elements are already of one type; undefined when x and y are not such
// a pair.
export function hostArrayElemCast(
  reg: HostFunctions | null,
  x: ResolvedType,
  y: ResolvedType,
): HostCastEntry | null | undefined {
  if (x.kind !== "array" || y.kind !== "array" || !(isHostArray(x) || isHostArray(y))) {
    return undefined;
  }
  if (resolvedTypeEqual(x.elem, y.elem)) return null;
  return hostImplicitCast(reg, x.elem, y.elem);
}

// HostUnifyFailure is where §5.3 failed: the input at index at, either of another category than the
// candidate's (category, 42804) or with no implicit cast to the common type (42846). from and to name
// the two types for the message.
export type HostUnifyFailure = {
  at: number;
  category: boolean;
  from: ResolvedType;
  to: ResolvedType;
};

// selectHostCommonType is §5.3's select_common_type over types in PostgreSQL's scan order, a bare
// NULL and (literal) a bare string literal taking no part.
export function selectHostCommonType(
  reg: HostFunctions | null,
  types: readonly ResolvedType[],
  literal: readonly boolean[] | null,
  builtin: BuiltinUnify,
): { common: ResolvedType } | { fail: HostUnifyFailure } {
  const skip = (i: number): boolean =>
    types[i]!.kind === "null" || (literal !== null && literal[i] === true);
  let cand = -1;
  let cat = "";
  let pref = false;
  for (let i = 0; i < types.length; i++) {
    if (skip(i)) continue;
    const t = types[i]!;
    if (cand < 0) {
      cand = i;
      ({ cat, pref } = typeCategory(t));
      continue;
    }
    if (resolvedTypeEqual(t, types[cand]!)) continue;
    const n = typeCategory(t);
    if (n.cat !== cat) {
      return { fail: { at: i, category: true, from: types[cand]!, to: t } };
    }
    if (
      !pref &&
      hostReaches(reg, types[cand]!, t, builtin) &&
      !hostReaches(reg, t, types[cand]!, builtin)
    ) {
      cand = i;
      cat = n.cat;
      pref = n.pref;
    }
  }
  const common = types[cand]!;
  for (let i = 0; i < types.length; i++) {
    if (!skip(i) && !hostReaches(reg, types[i]!, common, builtin)) {
      return { fail: { at: i, category: false, from: types[i]!, to: common } };
    }
  }
  return { common };
}

// hostUnifyError is the failure's error: a category mismatch is the form's own 42804 (mismatch,
// given the candidate type and the input's), an input with no implicit cast to the common type
// PostgreSQL's 42846 "<form> could not convert type X to Y" (coerce_to_common_type).
export function hostUnifyError(
  f: HostUnifyFailure,
  form: string,
  mismatch: (a: ResolvedType, b: ResolvedType) => EngineError,
): EngineError {
  if (f.category) return mismatch(f.from, f.to);
  return engineError(
    "cannot_coerce",
    `${form} could not convert type ${rtName(f.from)} to ${rtName(f.to)}`,
  );
}

// fixedMismatch is a form's category-mismatch 42804 whose message names no type.
export function fixedMismatch(msg: string): (a: ResolvedType, b: ResolvedType) => EngineError {
  return () => typeError(msg);
}

// convertToCommon converts node, an input of type from, to the common type to (§5.3 "Conversion"):
// wrapped in the registered implicit cast when either is host-registered, or in the element-wise
// array cast through it when either is an array of a host-registered type (a call of the cast's
// function per element, §5.2); an array of built-in elements whose values change converts
// element-wise by the built-in element cast (builtinArrayConvert); a bpchar to text is stripped.
// Any other built-in pair is converted by the form itself (an integer to decimal, an f32 to f64),
// so node is returned unchanged. cast reports a host cast was applied.
export function convertToCommon(
  reg: HostFunctions | null,
  node: RExpr,
  from: ResolvedType,
  to: ResolvedType,
): { out: RExpr; cast: boolean } {
  if (resolvedTypeEqual(from, to) || from.kind === "null") return { out: node, cast: false };
  const ac = hostArrayElemCast(reg, from, to);
  if (ac !== undefined) {
    if (ac === null) return { out: node, cast: false };
    const out: RExpr = {
      kind: "arrayCast",
      toElem: sigColType(ac.target),
      operand: node,
      typmod: null,
      hostElem: "call",
      hostFn: ac.fn,
      unifyCast: true,
    };
    return { out, cast: true };
  }
  if (from.kind === "array" && to.kind === "array") {
    return { out: builtinArrayConvert(node, from.elem, to.elem), cast: false };
  }
  if (isHostRegistered(from) || isHostRegistered(to)) {
    const c = hostImplicitCast(reg, from, to);
    if (c !== null && reg !== null) return { out: hostCastNode(reg, c, node), cast: true };
    return { out: node, cast: false };
  }
  if (from.kind === "bpchar" && to.kind === "text") return { out: bpcharToText(node), cast: false };
  return { out: node, cast: false };
}

// builtinArrayConvert converts node, an array of element type from, to an array of the common
// element type to (types.md §4): when the elements' values change (unifyWidens — an integer to
// decimal, an f32 to f64, bpchar and text), node is wrapped in the element-wise array cast to the
// unconstrained element type, a unifying cast that charges nothing (no operator_eval, as the scalar
// conversions to a common type charge none); a NULL array stays NULL and a NULL element NULL, and
// the dimensions and bounds are kept. Integer widths and an anonymous record's integer fields change
// no value, so node is returned unchanged.
export function builtinArrayConvert(node: RExpr, from: ResolvedType, to: ResolvedType): RExpr {
  if (!unifyWidens(from, to)) return node;
  const st = resolvedToScalar(to)!;
  return {
    kind: "arrayCast",
    toElem: { kind: "scalar", scalar: st },
    operand: node,
    typmod: null,
    unifyCast: true,
  };
}

// adaptLiteralToCommon reads a bare string literal as the common type: a host type's input, an
// enum's, array's or range's input, or the literal resolved in that type's context.
export function adaptLiteralToCommon(
  scope: Scope,
  e: Expr,
  to: ResolvedType,
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  if (to.kind === "host") return { node: hostLiteralConst(to.t, e), type: to };
  if (to.kind === "text" && e.kind === "literal" && e.literal.kind === "text") {
    return { node: { kind: "constText", value: e.literal.text }, type: to };
  }
  if (
    (to.kind === "enum" || to.kind === "array" || to.kind === "range") &&
    e.kind === "literal" &&
    e.literal.kind === "text"
  ) {
    const r = adaptStringLiteralToContainer(scope, e.literal.text, exprLocation(e), to, params);
    if (r !== null) return r;
    throw engineError("cannot_coerce", `could not convert type text to ${rtName(to)}`);
  }
  const r = resolve(scope, e, ctxOf(to), ag, params);
  if (!resolvedTypeEqual(r.type, to)) {
    throw engineError("cannot_coerce", `could not convert type ${rtName(r.type)} to ${rtName(to)}`);
  }
  return r;
}

// literalMask marks the bare string literals among exprs, or returns null when there are none.
export function literalMask(exprs: readonly Expr[]): boolean[] | null {
  let out: boolean[] | null = null;
  for (let i = 0; i < exprs.length; i++) {
    const e = exprs[i]!;
    if (e.kind === "literal" && e.literal.kind === "text") {
      if (out === null) out = exprs.map(() => false);
      out[i] = true;
    }
  }
  return out;
}

// literalAdaptsTo reports a common type a bare string literal at a common-type site is read as
// (types.md §5): a string-native type (category U, D or T), an enum, an array or a range. A numeric
// or boolean common type keeps the literal text (the site's 42804), and text and bpchar unify by
// their own rule.
function literalAdaptsTo(t: ResolvedType): boolean {
  switch (typeCategory(t).cat) {
    case "U":
    case "D":
    case "T":
    case "E":
    case "A":
    case "R":
      return true;
  }
  return false;
}

// builtinLiteralCommon is the type the bare string literals among a site's inputs are read as when
// no host-registered type is among them (types.md §5; host-types.md §5.3 step 1): the form's
// built-in rule folded over the other inputs, a bare NULL taking no part, when literalAdaptsTo it.
// null when there is no literal, no other typed input, the others do not unify (the form's own rule
// then reports it) or the common type keeps the literal text.
export function builtinLiteralCommon(
  types: readonly ResolvedType[],
  literal: readonly boolean[] | null,
  builtin: BuiltinUnify,
): ResolvedType | null {
  if (literal === null) return null;
  let common: ResolvedType | null = null;
  for (let i = 0; i < types.length; i++) {
    const t = types[i]!;
    if (literal[i] || t.kind === "null") continue;
    if (common === null) {
      common = t;
      continue;
    }
    const u = builtin(common, t);
    if (u === null) return null;
    common = u;
  }
  if (common === null || !literalAdaptsTo(common)) return null;
  return common;
}

// unifyHostInputs is §5.3 for a form whose inputs are resolved nodes (CASE, COALESCE,
// GREATEST/LEAST, ARRAY[…], a VALUES column): exprs, nodes and types are parallel and in PostgreSQL's
// scan order. null when neither §5.3 applies nor two array types differ (selectCommonApplies), the
// form's built-in rule then deciding: each bare string literal is first read in place as the built-in
// common type of the other inputs when that type takes one (builtinLiteralCommon), nodes and types
// updated. Otherwise each input not of the common type is converted in place (a literal read as the
// common type, a host value wrapped in its implicit cast, an array converted element-wise) and types
// updated, and the common type is returned; a failure is located at its input.
export function unifyHostInputs(
  scope: Scope,
  exprs: readonly Expr[],
  nodes: RExpr[],
  types: ResolvedType[],
  builtin: BuiltinUnify,
  form: string,
  mismatch: (a: ResolvedType, b: ResolvedType) => EngineError,
  ag: AggCtx,
  params: ParamTypes,
): ResolvedType | null {
  const literal = literalMask(exprs);
  if (!selectCommonApplies(types, literal)) {
    const common = builtinLiteralCommon(types, literal, builtin);
    if (common === null) return null;
    for (let i = 0; i < types.length; i++) {
      if (!literal![i] || resolvedTypeEqual(types[i]!, common)) continue;
      const e = exprs[i]!;
      let r: { node: RExpr; type: ResolvedType };
      try {
        r = adaptLiteralToCommon(scope, e, common, ag, params);
      } catch (err) {
        throw positionedAt(err, exprLocation(e));
      }
      nodes[i] = r.node;
      types[i] = r.type;
    }
    return null;
  }
  const reg = hostRegistryOf(scope);
  const sel = selectHostCommonType(reg, types, literal, withArrayRule(builtin));
  if ("fail" in sel) {
    throw positionedAt(hostUnifyError(sel.fail, form, mismatch), exprLocation(exprs[sel.fail.at]!));
  }
  const common = sel.common;
  for (let i = 0; i < types.length; i++) {
    if (literal?.[i]) {
      if (resolvedTypeEqual(types[i]!, common)) continue;
      const e = exprs[i]!;
      let r: { node: RExpr; type: ResolvedType };
      try {
        r = adaptLiteralToCommon(scope, e, common, ag, params);
      } catch (err) {
        throw positionedAt(err, exprLocation(e));
      }
      nodes[i] = r.node;
      types[i] = r.type;
      continue;
    }
    const { out, cast } = convertToCommon(reg, nodes[i]!, types[i]!, common);
    if (out !== nodes[i]) {
      nodes[i] = out;
      types[i] = common;
    }
    if (cast) params.attemptUnsafe = true;
  }
  return common;
}

// ---- a built-in function's slot (host-types.md §5.2) -----------------------------------------

// hostSlotCast is the registered implicit cast bringing host type h into a built-in function slot of
// family slot (host-types.md §5.2): the one implicit cast from h whose target is a member type of
// the family. null when none does, or when casts reach two member types (neither is chosen).
export function hostSlotCast(
  reg: HostFunctions | null,
  h: HostTypeEntry,
  slot: string,
): HostCastEntry | null {
  if (reg === null) return null;
  const src: HostSig = h.scalar ?? h;
  let found: HostCastEntry | null = null;
  for (const c of reg.casts) {
    if (
      c.context !== "implicit" ||
      !sigEqual(c.source, src) ||
      sigIsHost(c.target) ||
      !familyMatches(slot, sigResolved(c.target))
    ) {
      continue;
    }
    if (found !== null) return null;
    found = c;
  }
  return found;
}

// probeHostArg is the type of a built-in call's argument or a built-in operator's operand a,
// resolved once per scope (scope.hostProbes) to learn whether it is of a host type. The resolver of
// the call or operator resolves a again, so what the probe collected is dropped.
export function probeHostArg(
  scope: Scope,
  a: Expr,
  ag: AggCtx,
  params: ParamTypes,
): { t: ResolvedType; ok: boolean } {
  if (scope.hostProbes === null) scope.hostProbes = new Map();
  let pr = scope.hostProbes.get(a);
  if (pr === undefined) {
    const m = markProbe(ag, params);
    try {
      pr = { t: resolve(scope, a, null, ag, params).type, ok: true };
    } catch (err) {
      if (!(err instanceof EngineError)) throw err;
      pr = { t: { kind: "null" }, ok: false };
    }
    rewindProbe(ag, params, m);
    scope.hostProbes.set(a, pr);
  }
  return pr;
}

// castsHostToBuiltin reports a registered implicit cast from a host-registered type to a built-in
// one, the only conversion hostSlotArgs (and a built-in operator's or aggregate's host operand)
// applies.
export function castsHostToBuiltin(reg: HostFunctions | null): boolean {
  if (reg === null) return false;
  return reg.casts.some(
    (c) => c.context === "implicit" && sigIsHost(c.source) && !sigIsHost(c.target),
  );
}

// hostSlotArgs brings each host-registered argument of a built-in function call into its slot
// through a registered implicit cast (host-types.md §5.2) ahead of the function's own resolver, many
// of which take the argument's type as given (upper, the string and array functions): an argument no
// catalog row of the call's name and arity accepts as it is, and whose implicit casts reach the
// slot's family in those rows by exactly one cast, is read through that cast. A call with host
// functions of its name and arity is left to the argument-coercion pass, which scores the same
// conversion against them (arg-coercion.md §4.2), or, for a name a dedicated resolver owns, to
// resolveFuncCall's dispatch, which converts after the host functions decline (hostSlotConvert).
// args is returned unchanged when nothing converts; otherwise a copy with the converted arguments.
export function hostSlotArgs(
  scope: Scope,
  name: string,
  args: Expr[],
  star: boolean,
  ag: AggCtx,
  params: ParamTypes,
): Expr[] {
  const reg = hostRegistryOf(scope);
  if (reg?.takesCall(name, args.length)) return args;
  return hostSlotConvert(scope, name, args, star, ag, params);
}

// hostSlotConvert is hostSlotArgs whether or not the call's name has host functions.
export function hostSlotConvert(
  scope: Scope,
  name: string,
  args: Expr[],
  star: boolean,
  ag: AggCtx,
  params: ParamTypes,
): Expr[] {
  const reg = hostRegistryOf(scope);
  if (reg === null || !castsHostToBuiltin(reg) || args.length === 0 || star) {
    return args;
  }
  const builtins = reg.reservedTier();
  const rows = builtins
    .functionRows(name)
    .filter((o) => !o.variadic && o.argFamilies.length === args.length);
  if (rows.length === 0) return args;
  let out: Expr[] | null = null;
  for (let i = 0; i < args.length; i++) {
    const a = args[i]!;
    if (isAdaptableOperand(a) || (a.kind === "literal" && a.literal.kind === "null")) continue;
    // A call of a built-in scalar function returns a built-in type: no probe (which would resolve
    // nested calls once per level).
    if (
      a.kind === "funcCall" &&
      builtins.isScalarFunc(a.name) &&
      !isAggregateName(builtins, a.name) &&
      !reg.takesCall(a.name, a.args.length)
    ) {
      continue;
    }
    // A probe of the argument's type: the function's resolver resolves it again (and reports any
    // error, perhaps with a type hint the probe lacks), so what the probe collected is dropped.
    const pr = probeHostArg(scope, a, ag, params);
    const t = pr.t;
    if (!pr.ok || !isHostRegistered(t)) continue;
    let cast: HostCastEntry | null = null;
    let usable = true;
    for (const o of rows) {
      const fam = o.argFamilies[i]!;
      if (familyMatches(fam, t)) {
        usable = false; // a row takes the host value as it is
        break;
      }
      const c = hostSlotCast(reg, t.t, fam);
      if (c !== null) {
        if (cast !== null && cast !== c) {
          usable = false;
          break;
        }
        cast = c;
      }
    }
    if (!usable || cast === null) continue;
    if (out === null) out = args.slice();
    const loc = (a as { loc?: number }).loc;
    out[i] = {
      kind: "cast",
      inner: a,
      typeName: sigIsHost(cast.target) ? cast.target.name : cast.target,
      typeMod: null,
      loc,
      castLoc: loc,
    };
  }
  return out ?? args;
}

// ---- set operations (host-types.md §5.3) -----------------------------------------------------

// SetopConvert is one arm column's conversion to a set operation's common type (host-types.md
// §5.3): a registered implicit cast's function (fn; array, applied to each element of an array
// value), a bare string literal column read by a host
// type's input (input), or one read as a built-in type at resolve (literal, the resolved literal,
// types.md §5). null converts nothing.
export type SetopConvert =
  | { kind: "cast"; fn: number; array: boolean }
  | { kind: "input"; input: HostTypeEntry }
  | { kind: "literal"; node: RExpr };

// SetopColumn is a set operation's output column type with each arm's conversion to it (null for
// none).
export type SetopColumn = {
  type: ResolvedType;
  lhs: SetopConvert | null;
  rhs: SetopConvert | null;
};

// unifySetopArms unifies output column i of a set operation's arms — lhs and rhs, planned to the
// column types l and r — into the column's type, with each arm's conversion to it: host-types.md
// §5.3 when a host-registered type or a bare string literal column takes part
// (unifyHostSetopColumn), else the built-in rule (grammar.md §25), a mismatch located at the right
// arm's column (PostgreSQL's select_common_type). A recursive CTE unifies its two terms by it too
// (recursive-cte.md §2). scope resolves a literal column read as a built-in type.
export function unifySetopArms(
  reg: HostFunctions | null,
  op: SetOpKind,
  lhs: QueryExpr,
  rhs: QueryExpr,
  i: number,
  l: ResolvedType,
  r: ResolvedType,
  scope: Scope,
  ptypes: ParamTypes,
): SetopColumn {
  // A host-registered type among the two columns unifies by select_common_type, each arm's values
  // converted to it at execution (host-types.md §5.3).
  const host = unifyHostSetopColumn(reg, op, lhs, rhs, i, l, r, scope, ptypes);
  if (host !== null) return host;
  // A string-literal column facing a bpchar one adapts to bpchar (an unknown literal is skipped by
  // select_common_type — bpchar.md §5).
  if (l.kind === "text" && r.kind === "bpchar" && outputColumnIsStringLiteral(lhs, i)) {
    return { type: r, lhs: null, rhs: null };
  }
  try {
    return { type: unifySetopColumn(l, r, op), lhs: null, rhs: null };
  } catch (err) {
    throw positionedAt(err, outputColumnLocation(rhs, i));
  }
}

// unifyHostSetopColumn is host-types.md §5.3 for output column i of a set operation whose arms'
// column types are l and r: null when it does not apply (no host-registered type among them, and no
// bare string literal column read as the other arm's built-in type). Otherwise it returns the common
// type and each arm's conversion to it. A bare string literal column is unknown-typed and read by the
// common type's input; a failure is located at the arm's column. scope resolves a literal column
// read as a built-in type.
export function unifyHostSetopColumn(
  reg: HostFunctions | null,
  op: SetOpKind,
  lhs: QueryExpr,
  rhs: QueryExpr,
  i: number,
  l: ResolvedType,
  r: ResolvedType,
  scope: Scope,
  ptypes: ParamTypes,
): SetopColumn | null {
  const types = [l, r];
  const literal = [
    l.kind === "text" && outputColumnIsStringLiteral(lhs, i),
    r.kind === "text" && outputColumnIsStringLiteral(rhs, i),
  ];
  const arms = [lhs, rhs];
  if (!selectCommonApplies(types, literal)) {
    // With no host-registered type, a literal column beside a string-native, enum, array or range
    // column is read as that type (types.md §5): resolved here, its error located at the literal,
    // and the value replacing each of the arm's rows' text when they arrive.
    const common = builtinLiteralCommon(types, literal, commonType);
    if (common === null) return null;
    const conv: (SetopConvert | null)[] = [null, null];
    for (let k = 0; k < 2; k++) {
      if (!literal[k]) continue;
      const item = outputColumnUnknownItem(arms[k]!, i)!;
      let r: { node: RExpr; type: ResolvedType };
      try {
        r = adaptLiteralToCommon(
          scope,
          item.expr,
          common,
          { collecting: false, groupKeys: [], specs: [] },
          ptypes,
        );
      } catch (err) {
        throw positionedAt(err, exprLocation(item.expr));
      }
      conv[k] = { kind: "literal", node: r.node };
    }
    return { type: common, lhs: conv[0]!, rhs: conv[1]! };
  }
  const sel = selectHostCommonType(reg, types, literal, withArrayRule(commonType));
  if ("fail" in sel) {
    const mismatch = (a: ResolvedType, b: ResolvedType): EngineError =>
      engineError(
        "datatype_mismatch",
        `${setopName(op)} types ${rtName(a)} and ${rtName(b)} cannot be matched`,
      );
    throw positionedAt(
      hostUnifyError(sel.fail, setopName(op), mismatch),
      outputColumnLocation(arms[sel.fail.at]!, i),
    );
  }
  const common = sel.common;
  const conv: (SetopConvert | null)[] = [null, null];
  for (let k = 0; k < 2; k++) {
    const t = types[k]!;
    if (literal[k] && common.kind === "array") {
      // A literal column beside an array of a host type is read by the array's input, as beside a
      // built-in array (types.md §5).
      const item = outputColumnUnknownItem(arms[k]!, i)!;
      let r: { node: RExpr; type: ResolvedType };
      try {
        r = adaptLiteralToCommon(
          scope,
          item.expr,
          common,
          { collecting: false, groupKeys: [], specs: [] },
          ptypes,
        );
      } catch (err) {
        throw positionedAt(err, exprLocation(item.expr));
      }
      conv[k] = { kind: "literal", node: r.node };
    } else if (literal[k] && common.kind === "host") {
      // The literal is read at execution; a malformed one is reported here, at the literal.
      const item = outputColumnUnknownItem(arms[k]!, i);
      if (item !== undefined) hostLiteralConst(common.t, item.expr);
      conv[k] = { kind: "input", input: common.t };
    } else if (literal[k] || resolvedTypeEqual(t, common) || t.kind === "null") {
      // nothing to convert
    } else if (isHostArray(t) || isHostArray(common)) {
      // An array converts element-wise through the cast (§5.3 "Arrays of host types").
      const c = hostArrayElemCast(reg, t, common);
      if (c !== null && c !== undefined) {
        conv[k] = { kind: "cast", fn: c.fn, array: true };
        noteHostCall(ptypes, reg!, c.fn);
      }
    } else if (isHostRegistered(t) || isHostRegistered(common)) {
      const c = hostImplicitCast(reg, t, common);
      if (c !== null) {
        conv[k] = { kind: "cast", fn: c.fn, array: false };
        noteHostCall(ptypes, reg!, c.fn);
      }
    }
  }
  return { type: common, lhs: conv[0]!, rhs: conv[1]! };
}

// applySetopConverts converts an arm's rows in place by its columns' conversions, in row order:
// each non-NULL value of a cast column is charged the cast function's declared cost before its call,
// as an element of an array cast is (host-types.md §5.3), and of an array column each non-NULL
// element of each array; a literal column's text is read by the host type's input, or replaced by
// the literal resolved as the built-in type, evaluated for each row as the arm's item would be had
// it been written of that type (free for a constant). Every cast column's run prefetches in chunks
// (extensibility.md §4.2.1).
export function applySetopConverts(
  reg: HostFunctions | null,
  conv: readonly (SetopConvert | null)[],
  rows: Value[][],
  env: EvalEnv,
  m: Meter,
): void {
  for (let pos = 0; pos < conv.length; pos++) {
    const c = conv[pos];
    if (c === null || c === undefined) continue;
    if (c.kind === "literal") {
      for (const row of rows) {
        if (row[pos]!.kind !== "text") continue;
        row[pos] = evalExpr(c.node, [], env, m);
      }
    } else if (c.kind === "cast" && c.array) {
      // Each element of each array value, as the element-wise array cast converts it (§5.2): every
      // non-NULL element is charged before its call; dimensions and bounds are kept.
      const hf = reg!.functionAt(c.fn);
      for (const row of rows) {
        const v = row[pos]!;
        if (v.kind === "null") continue;
        row[pos] = hostCallElements(env.exec, hf, v as Value & { kind: "array" }, m);
      }
    } else if (c.kind === "cast") {
      const hf = reg!.functionAt(c.fn);
      const run = new HostValueRun(hf, env.exec);
      const at = (k: number): Value => rows[k]![pos]!;
      for (let k = 0; k < rows.length; k++) {
        const row = rows[k]!;
        if (row[pos]!.kind === "null") continue;
        m.charge(hf.cost);
        m.guard();
        if (hf.perByte > 0n) hf.chargeSize(m, row.slice(pos, pos + 1));
        row[pos] = run.call(k, rows.length, at, m, true);
      }
    } else {
      for (const row of rows) {
        const v = row[pos]!;
        if (v.kind !== "text") continue;
        row[pos] = parseHost(c.input, v.text);
      }
    }
  }
}
