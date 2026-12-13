// Host function signatures beyond one concrete scalar type per slot (spec/design/builtin-registration.md
// §3.1 items 1–2; extensibility.md §4.2.6): a FAMILY slot admitting every member of a scalars.toml
// family at no conversion cost, as a catalog row's slot does; PostgreSQL's POLYMORPHIC slots
// (anyelement, anyarray, anycompatible, anycompatiblearray, anyrange, anyenum) with its binding rule;
// CONTAINER fixed slots (an array or range type); and RESULT RULES (a fixed type, promoted,
// same_as_input, or a polymorphic result read back from the binding). A function whose signature uses
// none of these keeps the concrete path of extension.ts unchanged: HostFuncEntry.slots is null.
// Mirrors impl/go/host_signature.go.

import type { Expr } from "./ast.ts";
import { type ColType, type HostFuncDep, hostColType, scalarColType } from "./catalog.ts";
import { bindAggregateKernel } from "./engine_kernel.ts";
import { engineError } from "./errors.ts";
import type { FuncDef } from "./funcdef.ts";
import { commonType, exprLocation } from "./eval_ops.ts";
import {
  type AggCtx,
  type ArgSource,
  argFamily,
  argSourceSig,
  catalogSlotOf,
  cheapestCoercion,
  familyMatches,
  familyParamType,
  literalAdapts,
  noFuncOverload,
  type RExpr,
  type ResolvedType,
  resolvedToScalar,
  resolvedTypeEqual,
} from "./executor.ts";
import {
  checkHostResult,
  type HostFuncEntry,
  type HostFunctions,
  valueMatchesResult,
} from "./extension.ts";
import {
  castTargetType,
  hostCastNode,
  hostRegistryOf,
  noteHostCall,
  sigOfResolved,
  sigResolved,
} from "./host_resolve.ts";
import {
  type HostCastEntry,
  type HostSig,
  type HostTypeEntry,
  POLYMORPHIC_TYPE_NAMES,
  sigEqual,
  sigIsHost,
  sigIsRegistered,
  sigName,
  sigType,
  typeSlotEntry,
} from "./host_type.ts";
import {
  type CatPair,
  convertToCommon,
  hostImplicitCast,
  hostSlotCast,
  hostUnifyApplies,
  isHostRegistered,
  selectHostCommonType,
  sigCategory,
  typeCategory,
} from "./host_unify.ts";
import { adaptStringLiteralToContainer, containerParamType } from "./kernels.ts";
import { rangeByName, rangeElemOf, rangeElemResolved } from "./range.ts";
import { adoptUnknownArg, bpcharToText, resolve } from "./resolve.ts";
import { type ParamTypes, resolvedTypeOf, rtName, type Scope } from "./scope.ts";
import { overflow } from "./store.ts";
import { sameStoredType } from "./type_directory.ts";
import { ALL_SCALAR_TYPES, inRange, type ScalarType } from "./types.ts";
import type { Value } from "./value.ts";
import { checkArrayShape } from "./array_shape.ts";

// HostSlotKind is what one declared argument slot of a generic host function admits: "exact" one
// concrete type (sig, a scalar or host type, when ctype is null, else ctype, an array or range type);
// "family" every member type of a multi-member family at no cost (integer, float — a one-member
// family is canonicalized to the exact slot of its type); or a polymorphic pseudo-type.
export type HostSlotKind =
  | "exact"
  | "family"
  | "anyelement"
  | "anyarray"
  | "anycompatible"
  | "anycompatiblearray"
  | "anyrange"
  | "anyenum"
  // PostgreSQL's "any" (extensibility.md §4.2.8): one argument of any type, passed as it is, bound
  // to nothing; as a VARIADIC parameter, any number of them, each its own argument.
  | "any";

// HostSlot is one declared argument slot of a generic host function.
export type HostSlot = {
  kind: HostSlotKind;
  sig: HostSig; // exact with ctype null; NO_SIG otherwise
  ctype: ResolvedType | null; // exact: an array or range type
  family: string; // family
};

// HostResultRule is a generic host function's declared result: one fixed type (fixed.sig, or
// fixed.ctype, an array or range), the common type of the family-slot arguments (promoted,
// functions.md §2), the type of argument arg (sameAs, 0-based), or the polymorphic type poly read back
// from the binding (PostgreSQL's enforce_generic_type_consistency result rules).
export type HostResultRule =
  | { kind: "fixed"; fixed: HostSlot }
  | { kind: "promoted" }
  | { kind: "sameAs"; arg: number }
  | { kind: "poly"; poly: HostSlotKind };

// FAMILY_SLOT_PREFIX spells a family slot: "family:integer". The family names are scalars.toml's; the
// prefix keeps them apart from the type names they share (integer is i32, float is f64).
const FAMILY_SLOT_PREFIX = "family:";

// SAME_AS_INPUT_RULE spells the result rule "the type of argument n" (1-based): same_as_input is
// argument 1, same_as_input:N argument N — the catalog's aggregate code (functions.md §8) with an
// index.
const SAME_AS_INPUT_RULE = "same_as_input";

// NO_SIG is the placeholder argument or result type of a generic function's non-scalar position: no
// argument's type equals it (so the exact-signature match never selects a generic function), and a
// value is never converted for it.
export const NO_SIG = "" as ScalarType;

// slotPolymorphic reports a polymorphic slot.
export function slotPolymorphic(sl: HostSlot): boolean {
  return sl.kind !== "exact" && sl.kind !== "family";
}

// slotFamily1 reports a slot of PostgreSQL's first polymorphic family (one type variable bound
// exactly).
export function slotFamily1(sl: HostSlot): boolean {
  return (
    sl.kind === "anyelement" ||
    sl.kind === "anyarray" ||
    sl.kind === "anyrange" ||
    sl.kind === "anyenum"
  );
}

// slotFamily2 reports a slot of the anycompatible family (one type variable bound to a common type).
function slotFamily2(sl: HostSlot): boolean {
  return sl.kind === "anycompatible" || sl.kind === "anycompatiblearray";
}

// concreteScalar reports a slot naming one scalar or host type (no container, family or
// polymorphism).
export function concreteScalar(sl: HostSlot): boolean {
  return sl.kind === "exact" && sl.ctype === null;
}

// slotName is the slot's canonical spelling, for messages and the duplicate-signature check.
export function slotName(sl: HostSlot): string {
  switch (sl.kind) {
    case "exact":
      return sl.ctype !== null ? rtName(sl.ctype) : sigName(sl.sig);
    case "family":
      return FAMILY_SLOT_PREFIX + sl.family;
    default:
      return sl.kind;
  }
}

// polymorphicSlotKind is the polymorphic slot kind a pseudo-type name spells; null for any other
// name.
export function polymorphicSlotKind(name: string): HostSlotKind | null {
  return POLYMORPHIC_TYPE_NAMES.includes(name) ? (name as HostSlotKind) : null;
}

// familyMembers lists the role types of a role group (integer, float, or a role type's own), in
// scalar order; empty for a name that is no role group.
export function familyMembers(family: string): HostSig[] {
  return ALL_SCALAR_TYPES.filter((st) => argFamily(resolvedTypeOf(st)) === family);
}

function exactSlot(sig: HostSig): HostSlot {
  return { kind: "exact", sig, ctype: null, family: "" };
}

// parseHostSlot reads one declared argument type of a host function: a type name (a built-in or host
// scalar, an array T[] of one, a built-in range type), a family slot (family:integer), or a
// polymorphic pseudo-type. An unknown name is 42704.
export function parseHostSlot(types: readonly HostTypeEntry[], name: string): HostSlot {
  if (name.startsWith(FAMILY_SLOT_PREFIX)) {
    const fam = name.slice(FAMILY_SLOT_PREFIX.length);
    // A non-role type's family is the type alone (builtin-registration.md §7 step 6c item 6b): the
    // slot is that type's.
    const e = typeSlotEntry(fam);
    if (e !== null) return exactSlot(e);
    const members = familyMembers(fam);
    if (members.length === 0) {
      throw engineError("undefined_object", `type family ${JSON.stringify(fam)} does not exist`);
    }
    // A one-member family admits exactly its type: the slot is that type's.
    if (members.length === 1) return exactSlot(members[0]!);
    return { kind: "family", sig: NO_SIG, ctype: null, family: fam };
  }
  const k = polymorphicSlotKind(name);
  if (k !== null) return { kind: k, sig: NO_SIG, ctype: null, family: "" };
  const ct = containerType(types, name);
  if (ct !== null) return { kind: "exact", sig: NO_SIG, ctype: ct, family: "" };
  return exactSlot(sigType(types, name));
}

// containerType reads an array (T[], any number of [] pairs naming one array type, as in PostgreSQL)
// of a built-in or host scalar or a built-in range, or a built-in range type; null for a name that is
// neither. An array of an unknown element type is 42704.
export function containerType(types: readonly HostTypeEntry[], name: string): ResolvedType | null {
  let base = name;
  let array = false;
  while (base.endsWith("[]")) {
    base = base.slice(0, -2);
    array = true;
  }
  const r = rangeByName(base);
  if (r !== undefined) {
    const rt: ResolvedType = {
      kind: "range",
      elem: rangeElemResolved(rangeElemOf(r)),
    };
    return array ? { kind: "array", elem: rt } : rt;
  }
  if (!array) return null;
  let sig: HostSig;
  try {
    sig = sigType(types, base);
  } catch {
    throw engineError("undefined_object", `type ${JSON.stringify(name)} does not exist`);
  }
  return { kind: "array", elem: sigResolved(sig) };
}

// parseHostResult reads a host function's declared result against its slots: a fixed type,
// promoted, same_as_input[:N], or a polymorphic pseudo-type. A rule the slots cannot decide is 42P13,
// as PostgreSQL's CREATE FUNCTION rejects a polymorphic result with no polymorphic argument.
export function parseHostResult(
  types: readonly HostTypeEntry[],
  fn: string,
  name: string,
  slots: readonly HostSlot[],
): HostResultRule {
  const invalid = (detail: string) =>
    engineError(
      "invalid_function_definition",
      `host function ${fn}: cannot determine result data type: ${detail}`,
    );
  if (name === "promoted") {
    let family = "";
    for (const sl of slots) {
      if (sl.kind !== "family") continue;
      if (family !== "" && sl.family !== family) {
        throw invalid("a promoted result takes its family slots from one family");
      }
      family = sl.family;
    }
    if (family === "") throw invalid("a promoted result requires at least one family slot");
    return { kind: "promoted" };
  }
  if (name === SAME_AS_INPUT_RULE || name.startsWith(`${SAME_AS_INPUT_RULE}:`)) {
    let n = 1;
    if (name.startsWith(`${SAME_AS_INPUT_RULE}:`)) {
      const rest = name.slice(SAME_AS_INPUT_RULE.length + 1);
      const v = /^[+-]?[0-9]+$/.test(rest) ? Number.parseInt(rest, 10) : Number.NaN;
      if (!Number.isSafeInteger(v) || String(v) !== rest) {
        throw invalid(`${JSON.stringify(name)} names no argument`);
      }
      n = v;
    }
    if (n < 1 || n > slots.length) {
      throw invalid(`${name} names argument ${n} of ${slots.length}`);
    }
    return { kind: "sameAs", arg: n - 1 };
  }
  if (name.startsWith(FAMILY_SLOT_PREFIX)) {
    throw invalid("a family is not a result type; declare promoted or same_as_input");
  }
  if (name === "any") {
    throw invalid(
      '"any" is not a result type; declare same_as_input to return an "any" argument\'s type',
    );
  }
  const k = polymorphicSlotKind(name);
  if (k !== null) {
    if (k === "anyrange") {
      if (!slots.some((sl) => sl.kind === "anyrange")) {
        throw invalid("a result of type anyrange requires at least one input of type anyrange");
      }
    } else if (k === "anycompatible" || k === "anycompatiblearray") {
      if (!slots.some(slotFamily2)) {
        throw invalid(
          `a result of type ${name} requires at least one input of type anycompatible or anycompatiblearray`,
        );
      }
    } else if (!slots.some(slotFamily1)) {
      throw invalid(
        `a result of type ${name} requires at least one input of type anyelement, anyarray, anyenum or anyrange`,
      );
    }
    return { kind: "poly", poly: k };
  }
  return { kind: "fixed", fixed: parseHostSlot(types, name) };
}

// GenericSignature is a host function's resolved signature (resolveGenericSignature): its argument
// and result types — the concrete scalar slots, NO_SIG elsewhere — and, for a generic one, its slots
// and result rule (null for a function of concrete scalar types).
export type GenericSignature = {
  argTypes: HostSig[];
  result: HostSig;
  slots: HostSlot[] | null;
  rule: HostResultRule | null;
};

// resolveGenericSignature reads a host function's declared argument and result type names
// (newHostFunction): slots stays null when every slot is one concrete scalar or host type and the
// result one fixed one, so such a function keeps the concrete path exactly. 42704 for an unknown
// type, 42P13 for a result the slots cannot decide, and 22023 for a lane kernel with a generic
// signature or an engine kernel with a polymorphic or container one. seeding marks jed's own
// registrations (the reserved operators' functions), whose engine kernel may take a polymorphic slot
// and result (engineKernelSignature).
export function resolveGenericSignature(
  types: readonly HostTypeEntry[],
  name: string,
  argTypeNames: readonly string[],
  resultName: string,
  laneOrKernel: "lane" | "engine" | null,
  seeding = false,
): GenericSignature {
  const slots: HostSlot[] = [];
  let generic = false;
  for (const n of argTypeNames) {
    let sl: HostSlot;
    try {
      sl = parseHostSlot(types, n);
    } catch {
      throw engineError("undefined_object", `host function ${name}: unknown argument type ${n}`);
    }
    slots.push(sl);
    generic ||= !concreteScalar(sl);
  }
  let rule: HostResultRule;
  try {
    rule = parseHostResult(types, name, resultName, slots);
  } catch (e) {
    if (e instanceof Error && (e as { state?: string }).state === "undefined_object") {
      throw engineError(
        "undefined_object",
        `host function ${name}: unknown result type ${resultName}`,
      );
    }
    throw e;
  }
  generic ||= rule.kind !== "fixed" || !concreteScalar(rule.fixed);
  const argTypes = slots.map((sl) => (concreteScalar(sl) ? sl.sig : NO_SIG));
  const result = rule.kind === "fixed" && concreteScalar(rule.fixed) ? rule.fixed.sig : NO_SIG;
  if (!generic) return { argTypes, result, slots: null, rule: null };
  if (laneOrKernel === "lane") {
    throw engineError(
      "invalid_parameter_value",
      `host function ${name}: a lane kernel takes concrete scalar argument and result types, not a family, polymorphic or container signature`,
    );
  }
  if (laneOrKernel === "engine" && !engineKernelSignature(slots, rule, seeding)) {
    // An engine kernel's contract slots name layout classes and built-in types, so a family slot
    // meets one when every member does (builtin-registration.md §7 step 6c item 3); a polymorphic or
    // container slot meets none a registration may name.
    throw engineError(
      "invalid_parameter_value",
      `host function ${name}: an engine kernel takes concrete scalar or family argument types and a concrete scalar, promoted or same_as_input result, not a polymorphic or container signature`,
    );
  }
  return { argTypes, result, slots, rule };
}

// engineKernelSignature reports a generic signature an engine kernel may take: concrete scalar and
// family slots, and a concrete scalar, promoted or same_as_input result. While jed's own
// registrations seed (reserved: the polymorphic operator rows' functions, array_cat, range_union, …),
// a polymorphic slot and result are also taken, each meeting only the contract slot of the same
// pseudo-type, and a fixed container slot or result (jsonb_set's text[] path, string_to_array →
// text[]), meeting the contract slot naming that type (engine_kernel.ts resolveEngineKernel); a
// host's function naming a kernel may not take one yet.
function engineKernelSignature(
  slots: readonly HostSlot[],
  rule: HostResultRule,
  reserved: boolean,
): boolean {
  for (const sl of slots) {
    if (
      !concreteScalar(sl) &&
      sl.kind !== "family" &&
      !(reserved && (slotPolymorphic(sl) || sl.ctype !== null))
    ) {
      return false;
    }
  }
  if (reserved && (rule.kind === "poly" || (rule.kind === "fixed" && rule.fixed.ctype !== null))) {
    return true;
  }
  return (
    rule.kind === "promoted" ||
    rule.kind === "sameAs" ||
    (rule.kind === "fixed" && concreteScalar(rule.fixed))
  );
}

// remapResolved returns t with every host type entry replaced through remap (freezeHosts' remap): a
// copy when t holds a remapped host type, t itself otherwise.
export function remapResolved(
  t: ResolvedType,
  remap: Map<HostTypeEntry, HostTypeEntry>,
): ResolvedType {
  switch (t.kind) {
    case "host": {
      const h = remap.get(t.t);
      return h === undefined ? t : { kind: "host", t: h };
    }
    case "array":
    case "range":
      return { kind: t.kind, elem: remapResolved(t.elem, remap) };
    default:
      return t;
  }
}

// remapSlot is remapResolved over one slot.
export function remapSlot(sl: HostSlot, remap: Map<HostTypeEntry, HostTypeEntry>): HostSlot {
  const sig = sigIsHost(sl.sig) ? (remap.get(sl.sig) ?? sl.sig) : sl.sig;
  const ctype = sl.ctype === null ? null : remapResolved(sl.ctype, remap);
  return { ...sl, sig, ctype };
}

// remapRule is remapSlot over a result rule's fixed type.
export function remapRule(
  r: HostResultRule,
  remap: Map<HostTypeEntry, HostTypeEntry>,
): HostResultRule {
  return r.kind === "fixed" ? { kind: "fixed", fixed: remapSlot(r.fixed, remap) } : r;
}

// signatureSlots is a host function's signature as slots: its declared slots when generic, else one
// exact slot per concrete argument type.
export function signatureSlots(f: {
  slots: readonly HostSlot[] | null;
  argTypes: readonly HostSig[];
}): readonly HostSlot[] {
  return f.slots ?? f.argTypes.map(exactSlot);
}

// sameSignature reports two host functions' signatures equal slot by slot (the duplicate-signature
// check), a one-member family and its type, or T[] and T[][], being one.
export function sameSignature(
  a: { slots: readonly HostSlot[] | null; argTypes: readonly HostSig[] },
  b: { slots: readonly HostSlot[] | null; argTypes: readonly HostSig[] },
): boolean {
  const x = signatureSlots(a);
  const y = signatureSlots(b);
  return x.length === y.length && x.every((sl, i) => slotName(sl) === slotName(y[i]!));
}

// ruleSpelling is a result rule's canonical spelling, the form a persisted dependency records
// (builtin-registration.md §7 step 7b): promoted, same_as_input (argument 1) or same_as_input:N, a
// polymorphic pseudo-type, or a fixed slot's name.
export function ruleSpelling(r: HostResultRule): string {
  switch (r.kind) {
    case "promoted":
      return "promoted";
    case "sameAs":
      return r.arg === 0 ? SAME_AS_INPUT_RULE : `${SAME_AS_INPUT_RULE}:${r.arg + 1}`;
    case "poly":
      return r.poly;
    case "fixed":
      return slotName(r.fixed);
  }
}

// depSpellings are a generic function's persisted signature spellings (format v85): per argument ""
// for a concrete scalar slot (recorded as a type reference), else the slot's canonical name; and the
// result rule's spelling, "" for a concrete scalar result. null for a concrete function.
export function depSpellings(f: {
  slots: readonly HostSlot[] | null;
  rule: HostResultRule | null;
}): { args: string[]; result: string } | null {
  if (f.slots === null) return null;
  const args = f.slots.map((sl) => (concreteScalar(sl) ? "" : slotName(sl)));
  const r = f.rule!;
  const result = r.kind !== "fixed" || !concreteScalar(r.fixed) ? ruleSpelling(r) : "";
  return { args, result };
}

// depArgName is a dependency's argument i as the list sorts it (format.md v31, v74, v85): a type
// reference's type name, or a slot's spelling.
export function depArgName(d: HostFuncDep, i: number): string {
  const spelling = d.argSpellings?.[i] ?? "";
  return spelling !== "" ? spelling : sigName(d.argTypes[i]!);
}

// DROP, RENAME and changes to parameter defaults consult the same SQL identity as the resolver.
export function depNamesDefinition(d: HostFuncDep, def: FuncDef): boolean {
  return (
    d.file &&
    d.name === def.name &&
    d.argTypes.length === def.params.length &&
    def.params.every((p, i) => p.type === d.argSpellings?.[i])
  );
}

// depSigMatches reports whether a dependency names f's signature: its name, and per argument the same
// type (a concrete slot) or the same slot spelling (builtin-registration.md §7 step 7b).
export function depSigMatches(d: HostFuncDep, f: HostFuncEntry): boolean {
  if (f.def !== null) return depNamesDefinition(d, f.def);
  if (d.file || d.name !== f.name) return false;
  if (d.argTypes.length !== f.argTypes.length) return false;
  for (let i = 0; i < d.argTypes.length; i++) {
    const sl = f.slots?.[i];
    const want = sl !== undefined && !concreteScalar(sl) ? slotName(sl) : "";
    const have = d.argSpellings?.[i] ?? "";
    if (want !== have) return false;
    if (want === "" && !sigEqual(d.argTypes[i]!, f.argTypes[i]!)) return false;
  }
  return true;
}

// depSigMatches selects by name and slot spelling. Verify the directory identities
// of its concrete host types separately. A change of result name is a function
// mismatch, checked by depImplementationMatches.
export function depTypesMatch(d: HostFuncDep, f: HostFuncEntry): boolean {
  for (let i = 0; i < d.argTypes.length; i++) {
    const arg = d.argTypes[i]!;
    if (sigIsHost(arg) && !sameStoredType(arg, f.argTypes[i]!)) return false;
  }
  return (
    !sigIsHost(d.result) || !sigEqual(d.result, f.result) || sameStoredType(d.result, f.result)
  );
}

// A signature selects the overload, while these fields verify the implementation used to
// compute the stored values. REINDEX can refresh them without changing the overload.
export function depImplementationMatches(d: HostFuncDep, f: HostFuncEntry): boolean {
  if (f.def !== null) {
    return (
      f.unavailable === null &&
      d.componentId === f.def.kernel &&
      d.semanticVersion === f.def.version &&
      d.resultSpelling === f.def.result
    );
  }
  if (d.componentId !== f.componentId || d.semanticVersion !== f.semanticVersion) return false;
  const spelling = depSpellings(f)?.result ?? "";
  return (d.resultSpelling ?? "") === spelling && (spelling !== "" || sigEqual(d.result, f.result));
}

// resultMayCollate reports whether a function's result may be of a collatable type: a declared text
// result, or a generic one that may be text (a family, same-as or polymorphic element rule over a slot
// that admits text). Collation is derived over the parse tree, before resolution decides a generic
// call's result (collation.md §1).
export function resultMayCollate(f: HostFuncEntry): boolean {
  const collatable = (t: HostSig): boolean => t === "text" || t === "bpchar";
  if (f.slots === null || f.rule === null) return collatable(f.result);
  const r = f.rule;
  switch (r.kind) {
    case "fixed":
      return concreteScalar(r.fixed) && collatable(r.fixed.sig);
    case "sameAs": {
      const sl = f.slots[r.arg]!;
      return (
        sl.kind === "anyelement" ||
        sl.kind === "anycompatible" ||
        sl.kind === "any" ||
        (concreteScalar(sl) && collatable(sl.sig))
      );
    }
    case "poly":
      return r.poly === "anyelement" || r.poly === "anycompatible";
    default:
      return false;
  }
}

// ---- binding a generic candidate to a call (scoring) ----------------------------------------------

// GenericBinding is a generic host candidate bound to one call's arguments: its score, each
// position's target type, and the polymorphic type variables.
export type GenericBinding = {
  score: number;
  // target is each position's type after conversion; null for an unknown argument in a polymorphic
  // slot, whose target the binding decides at adoption.
  target: (ResolvedType | null)[];
  // casts holds per position a registered implicit host cast converting the argument, or null.
  casts: (HostCastEntry | null)[];
  // exact counts the positions an argument fills with its own type, a polymorphic slot never
  // counting (PostgreSQL's func_select_candidate "most exact matches").
  exact: number;
  // elem is the family-1 type variable (anyelement / anyarray / anyrange / anyenum); rng the range
  // type an anyrange argument bound; compat the family-2 common type. null when undetermined.
  elem: ResolvedType | null;
  rng: ResolvedType | null;
  compat: ResolvedType | null;
  // unknown marks a position whose argument is unknown-typed for this candidate (a bare NULL or $N,
  // or a bare string literal in a polymorphic slot, or any bare literal in the literal retry).
  unknown: boolean[];
};

// CallArg is one call argument as the binding reads it.
export type CallArg = {
  src: ArgSource;
  ty: ResolvedType;
  literal: boolean; // a bare string literal
};

// GenericCall is a chosen generic candidate's per-call types: the types its arguments convert to
// (sigs), each argument's type after conversion as the kernel receives it (ctys, call order), and its
// result type (adoptGeneric).
export type GenericCall = { sigs: HostSig[]; ctys: ResolvedType[]; result: ResolvedType };

// numericLiteral reports a bare integer or decimal constant, which adapts to its context's type.
function numericLiteral(a: CallArg): boolean {
  return a.src.kind === "intLiteral" || a.src.kind === "decimalLiteral";
}

// ownSig is a typed argument's signature type (a preloaded type by its scalar); a literal is its
// default type; null for an unknown or container argument.
function ownSig(a: CallArg): HostSig | null {
  return a.src.kind === "typed" ? sigOfResolved(a.ty) : argSourceSig(a.src);
}

// bindGeneric binds generic host function fn to the call's arguments (arg-coercion.md §4 extended,
// extensibility.md §4.2.6): null when fn is not a candidate — a typed argument no slot conversion
// admits, or an inconsistent polymorphic binding (PostgreSQL's check_generic_type_consistency). When
// retry is set (the bare-string-literal retry, functions.md §9.1), every bare literal is unknown and a
// typed argument must fill its slot exactly.
export function bindGeneric(
  reg: HostFunctions | null,
  fn: HostFuncEntry,
  args: readonly CallArg[],
  retry: boolean,
): GenericBinding | null {
  const slots = fn.slots!;
  const n = args.length;
  // The positions are bound over the scratch arrays first, so a candidate they reject allocates
  // nothing; an admitted one's are copied out. Binding never re-enters bindGeneric.
  const target = scratchTarget;
  const casts = scratchCasts;
  const unknown = scratchUnknown;
  for (let i = 0; i < n; i++) {
    const a = args[i]!;
    const sl = slots[i]!;
    // Grown by push, so the scratch arrays stay packed.
    if (i === target.length) {
      target.push(null);
      casts.push(null);
      unknown.push(false);
    }
    target[i] = null;
    casts[i] = null;
    // A bare string literal is text to an "any" slot, as to jed's own concat (functions.md §9.1):
    // unknown only in the literal retry.
    unknown[i] =
      a.src.kind === "unknown" ||
      (a.literal && (retry || (slotPolymorphic(sl) && sl.kind !== "any")));
  }
  let score = 0;
  let exact = 0;
  // Concrete and family slots, position by position.
  for (let i = 0; i < n; i++) {
    const sl = slots[i]!;
    const a = args[i]!;
    if (sl.kind === "any" && !unknown[i]) {
      // "any" takes the argument as it is, at no cost, and never counts as an exact match.
      target[i] = a.ty;
      continue;
    }
    if (slotPolymorphic(sl)) continue;
    if (unknown[i]) {
      if (a.literal && !literalFits(sl)) return null;
      continue;
    }
    const c = slotConversion(reg, sl, a);
    if (c === null || (retry && c.cost !== 0)) return null;
    score += c.cost;
    target[i] = c.target;
    casts[i] = c.cast;
    if (c.exact) exact++;
  }
  const b: GenericBinding = {
    score,
    target: target.slice(0, n),
    casts: casts.slice(0, n),
    exact,
    elem: null,
    rng: null,
    compat: null,
    unknown: unknown.slice(0, n),
  };
  if (!bindFamily1(b, slots, args) || !bindFamily2(b, reg, slots, args, retry)) return null;
  return b;
}

// bindGeneric's scratch positions (it never re-enters itself), cleared per call.
const scratchTarget: (ResolvedType | null)[] = [];
const scratchCasts: (HostCastEntry | null)[] = [];
const scratchUnknown: boolean[] = [];

// literalFits reports whether a bare string literal may be read as a value of a non-polymorphic slot
// in the literal retry (functions.md §9.1): a host or non-role built-in type's input, text's, or an
// array or range slot's input — '{a,b}' into text[], '[1,5)' into int8range, as PostgreSQL coerces an
// unknown literal to its slot's type (builtin-registration.md §3.1 item 5). A family slot (integer,
// float) reads none.
function literalFits(sl: HostSlot): boolean {
  if (sl.kind === "family") return false;
  if (sl.ctype !== null) return true;
  if (sigIsHost(sl.sig)) return true;
  const cs = catalogSlotOf(sigResolved(sl.sig));
  return cs !== null && literalAdapts(cs);
}

// slotConversion prices a typed argument into a concrete, container or family slot: the cost, the
// type it takes, the registered implicit host cast converting it (or null), whether it fills the slot
// with its own type; null when nothing admits it. The costs are arg-coercion.md §3's, as for a
// built-in family slot (a member type at 0) and a host exact slot (a registered implicit cast at its
// coercion cost).
function slotConversion(
  reg: HostFunctions | null,
  sl: HostSlot,
  a: CallArg,
): { cost: number; target: ResolvedType; cast: HostCastEntry | null; exact: boolean } | null {
  if (sl.kind === "family") {
    if (familyMatches(sl.family, a.ty)) return { cost: 0, target: a.ty, cast: null, exact: true };
    const h = a.src.kind === "typed" ? a.src.host : undefined;
    if (h !== undefined && !h.preloaded()) {
      const hc = hostSlotCast(reg, h, sl.family);
      if (hc === null) return null;
      return { cost: hc.cost, target: sigResolved(hc.target), cast: hc, exact: false };
    }
    const c = cheapestCoercion(a.src, (to) => argFamily(resolvedTypeOf(to)) === sl.family);
    if (c === null) return null;
    return { cost: c.cost, target: resolvedTypeOf(c.to), cast: null, exact: false };
  }
  if (sl.ctype !== null) {
    const ct = sl.ctype;
    if (resolvedTypeEqual(a.ty, ct)) return { cost: 0, target: a.ty, cast: null, exact: true };
    // An array whose elements widen implicitly fills an array slot (PostgreSQL's implicit array
    // coercion over the element's implicit cast), at the element conversion's cost.
    const cc = reg?.catalogCast(a.ty, ct, "implicit") ?? null;
    if (cc !== null) return { cost: cc.cost, target: ct, cast: cc, exact: false };
    if (ct.kind === "array" && a.ty.kind === "array") {
      const st = resolvedToScalar(a.ty.elem);
      const to = resolvedToScalar(ct.elem);
      if (st !== null && to !== null) {
        const c = cheapestCoercion({ kind: "typed", ty: st }, (t) => t === to);
        if (c !== null) return { cost: c.cost, target: ct, cast: null, exact: false };
      }
    }
    return null;
  }
  const own = ownSig(a);
  if (own !== null && sigEqual(own, sl.sig)) {
    return { cost: 0, target: sigResolved(sl.sig), cast: null, exact: true };
  }
  if (own === null && a.src.kind === "typed" && a.src.host === undefined) {
    // A catalog type's value (no signature type) converts only by a database's catalog cast
    // (builtin-registration.md D12b).
    const to = sigResolved(sl.sig);
    const cc = reg?.catalogCast(a.ty, to, "implicit") ?? null;
    if (cc !== null) return { cost: cc.cost, target: to, cast: cc, exact: false };
    return null;
  }
  if (sigIsRegistered(sl.sig) || (own !== null && sigIsRegistered(own))) {
    if (own === null || reg === null) return null;
    const hc = reg.implicitCast(own, sl.sig);
    if (hc === null) return null;
    return { cost: hc.cost, target: sigResolved(sl.sig), cast: hc, exact: false };
  }
  const c = cheapestCoercion(a.src, (to) => to === sl.sig);
  if (c === null) return null;
  return { cost: c.cost, target: sigResolved(sl.sig), cast: null, exact: false };
}

// bindFamily1 binds the anyelement / anyarray / anyrange / anyenum type variable (PostgreSQL's
// check_generic_type_consistency): every typed argument there must agree exactly — an anyarray
// argument by its element type, an anyrange one by its subtype — and an anyenum's type must be an
// enum. A bare numeric constant in an element slot adapts to the type the others bound (a literal is
// an untyped constant, types.md §6), at its arg-coercion cost; with none bound it binds its own type.
function bindFamily1(b: GenericBinding, slots: readonly HostSlot[], args: readonly CallArg[]) {
  const bind = (t: ResolvedType): boolean => {
    if (b.elem === null) {
      b.elem = t;
      return true;
    }
    return resolvedTypeEqual(b.elem, t);
  };
  let isEnum = false;
  for (let i = 0; i < slots.length; i++) {
    const sl = slots[i]!;
    if (!slotFamily1(sl) || b.unknown[i]) {
      isEnum ||= sl.kind === "anyenum";
      continue;
    }
    const a = args[i]!;
    switch (sl.kind) {
      case "anyarray":
        if (a.ty.kind !== "array" || !bind(a.ty.elem)) return false;
        b.target[i] = a.ty;
        break;
      case "anyrange":
        if (a.ty.kind !== "range" || !bind(a.ty.elem)) return false;
        if (b.rng !== null && !resolvedTypeEqual(b.rng, a.ty)) return false;
        b.rng = a.ty;
        b.target[i] = a.ty;
        break;
      default: // anyelement, anyenum
        isEnum ||= sl.kind === "anyenum";
        if (numericLiteral(a)) continue; // adapts below, once the typed arguments have bound
        if (!bind(a.ty)) return false;
        b.target[i] = a.ty;
    }
  }
  for (let i = 0; i < slots.length; i++) {
    const sl = slots[i]!;
    const a = args[i]!;
    if (
      !(sl.kind === "anyelement" || sl.kind === "anyenum") ||
      b.unknown[i] ||
      !numericLiteral(a)
    ) {
      continue;
    }
    const r = adaptLiteral(b.elem, a);
    if (r === null) return false;
    b.elem = r.v;
    b.score += r.cost;
    b.target[i] = b.elem;
  }
  return !isEnum || b.elem === null || b.elem.kind === "enum";
}

// adaptLiteral fits a bare numeric constant into the type variable v: its own type binds an unbound
// variable; a bound one takes the literal when it is the literal's own type or one of the types the
// literal adapts to (arg-coercion.md §3's literal and value rows), at that row's cost. null when it
// does not fit.
function adaptLiteral(
  v: ResolvedType | null,
  a: CallArg,
): { v: ResolvedType; cost: number } | null {
  if (v === null) return { v: a.ty, cost: 0 };
  if (resolvedTypeEqual(v, a.ty)) return { v, cost: 0 };
  const to = resolvedToScalar(v);
  if (to === null) return null;
  const c = cheapestCoercion(a.src, (t) => t === to);
  return c === null ? null : { v, cost: c.cost };
}

// bindFamily2 binds the anycompatible type variable to the common type of its typed arguments (an
// anycompatiblearray argument by its element type) — jed's common-type rule (commonType, grammar.md
// §25), PostgreSQL's select_common_type over implicit casts when a host-registered type is among them
// (host-types.md §5.3) — then fits the bare numeric constants as bindFamily1 does, widening the common
// type to one the constant needs (an integer with 2.5 is decimal). Each position costs the conversion
// of its argument to the common type. With every argument unknown the variable stays unbound (text at
// adoption).
function bindFamily2(
  b: GenericBinding,
  reg: HostFunctions | null,
  slots: readonly HostSlot[],
  args: readonly CallArg[],
  retry: boolean,
): boolean {
  const types: ResolvedType[] = [];
  const literalAt: number[] = [];
  for (let i = 0; i < slots.length; i++) {
    const sl = slots[i]!;
    if (!slotFamily2(sl) || b.unknown[i]) continue;
    const a = args[i]!;
    if (sl.kind === "anycompatiblearray") {
      if (a.ty.kind !== "array") return false;
      types.push(a.ty.elem);
    } else if (numericLiteral(a)) {
      literalAt.push(i);
    } else {
      types.push(a.ty);
    }
  }
  let common: ResolvedType | null = null;
  if (types.length > 0) {
    common = compatibleCommon(reg, types);
    if (common === null) return false;
  }
  for (const i of literalAt) {
    const r = adaptLiteral(common, args[i]!);
    if (r !== null) {
      common = r.v;
      continue;
    }
    const c = commonType(common!, args[i]!.ty);
    if (c === null) return false;
    common = c;
  }
  if (common === null) return true;
  b.compat = common;
  for (let i = 0; i < slots.length; i++) {
    const sl = slots[i]!;
    if (!slotFamily2(sl) || b.unknown[i]) continue;
    const a = args[i]!;
    const from = sl.kind === "anycompatiblearray" && a.ty.kind === "array" ? a.ty.elem : a.ty;
    const cost = compatibleCost(reg, a, from, common);
    if (cost === null || (retry && cost !== 0)) return false;
    b.score += cost;
    b.target[i] = sl.kind === "anycompatiblearray" ? { kind: "array", elem: common } : common;
  }
  return true;
}

// compatibleCommon is the common type of types: PostgreSQL's select_common_type over implicit casts
// when a host-registered type (or an array of one) is among them, else jed's built-in rule folded
// left to right. null when there is none.
function compatibleCommon(
  reg: HostFunctions | null,
  types: readonly ResolvedType[],
): ResolvedType | null {
  if (hostUnifyApplies(types, null)) {
    const sel = selectHostCommonType(reg, types, null, commonType);
    return "common" in sel ? sel.common : null;
  }
  let common = types[0]!;
  for (const t of types.slice(1)) {
    const c = commonType(common, t);
    if (c === null) return null;
    common = c;
  }
  return common;
}

// compatibleCost is the cost of converting an argument of type from (an anycompatible argument, or an
// anycompatiblearray argument's element type) to the common type to: 0 when equal, the arg-coercion
// row's cost when one converts it (a literal by its literal rows), the cast's coercion cost through a
// registered implicit cast, and 0 for the remaining conversions the common-type rule admits (bpchar and text).
// null when nothing converts it.
function compatibleCost(
  reg: HostFunctions | null,
  a: CallArg,
  from: ResolvedType,
  to: ResolvedType,
): number | null {
  if (resolvedTypeEqual(from, to)) return 0;
  if (isHostRegistered(from) || isHostRegistered(to)) {
    return hostImplicitCast(reg, from, to)?.cost ?? null;
  }
  const st = resolvedToScalar(from);
  const tt = resolvedToScalar(to);
  if (st !== null && tt !== null) {
    const src: ArgSource = resolvedTypeEqual(from, a.ty) ? a.src : { kind: "typed", ty: st };
    const c = cheapestCoercion(src, (t) => t === tt);
    if (c !== null) return c.cost;
  }
  return 0;
}

// ---- adoption: the chosen candidate's conversions and result ---------------------------------------

// adoptGeneric applies the chosen generic candidate's binding to the call (PostgreSQL's
// enforce_generic_type_consistency): it settles an undetermined type variable (anycompatible takes
// text; anyelement and its family are 42804), converts or re-resolves each argument into its target (a
// registered implicit cast, an array's element conversion, a numeric constant re-resolved in its type,
// an unknown argument adopting the type its slot binds), rewriting rargs and tys to the converted
// arguments, and returns the per-call types the kernel's values are converted to and the result type.
export function adoptGeneric(
  scope: Scope,
  name: string,
  fn: HostFuncEntry,
  b: GenericBinding,
  cargs: readonly CallArg[],
  args: readonly Expr[],
  rargs: RExpr[],
  tys: ResolvedType[],
  ag: AggCtx,
  params: ParamTypes,
): GenericCall {
  const reg = hostRegistryOf(scope);
  const slots = fn.slots!;
  const hasFamily1 = slots.some(slotFamily1);
  const hasFamily2 = slots.some(slotFamily2);
  if (hasFamily1 && b.elem === null) {
    throw engineError(
      "datatype_mismatch",
      "could not determine polymorphic type because input has type unknown",
    );
  }
  if (hasFamily2 && b.compat === null) b.compat = { kind: "text" };
  const ctys = tys.slice();
  for (let i = 0; i < slots.length; i++) {
    const sl = slots[i]!;
    const a = cargs[i]!;
    let target = b.target[i]!;
    if (b.target[i] === null) {
      // An unknown argument in a polymorphic slot: the type its slot binds.
      switch (sl.kind) {
        case "anyelement":
        case "anyenum":
          target = b.elem!;
          break;
        case "anyarray":
          target = arrayOfType(b.elem!);
          break;
        case "anyrange":
          if (b.rng === null) {
            throw engineError(
              "datatype_mismatch",
              "could not determine polymorphic type anyrange because input has type unknown",
            );
          }
          target = b.rng;
          break;
        case "anycompatible":
          target = b.compat!;
          break;
        case "anycompatiblearray":
          target = arrayOfType(b.compat!);
          break;
        case "any":
          // An unknown argument in an "any" slot: a bare NULL (or string literal, in the literal
          // retry) is text, as jed's own concat reads one; a bare $N stays undetermined, 42P18 when
          // the statement's parameter types are settled, as PostgreSQL leaves it.
          if (args[i]!.kind === "param") continue;
          target = { kind: "text" };
          break;
        default:
          // An unknown argument in a concrete or family slot takes the slot's type, a family its
          // parameter type (functions.md §9.1).
          if (sl.kind === "family") target = familyParamType(sl.family)!;
          else if (sl.ctype !== null) target = sl.ctype;
          else target = sigResolved(sl.sig);
      }
    }
    const hc = b.casts[i];
    if (b.unknown[i]) {
      const r = adoptUnknownTo(scope, args[i]!, a.literal, target, rargs[i]!, ag, params);
      rargs[i] = r.node;
      ctys[i] = r.type;
    } else if (hc !== null && hc !== undefined) {
      rargs[i] = hostCastNode(reg!, hc, rargs[i]!);
      ctys[i] = castTargetType(hc);
      noteHostCall(params, reg!, hc.fn);
    } else if (numericLiteral(a) && !resolvedTypeEqual(a.ty, target) && target.kind !== "decimal") {
      // A bare numeric constant is re-resolved in its target type (literal adaptation).
      const st = resolvedToScalar(target);
      if (st === null) throw noFuncOverload(name);
      const r = resolve(scope, args[i]!, st, ag, params);
      rargs[i] = r.node;
      ctys[i] = r.type;
    } else if (resolvedTypeEqual(a.ty, target)) {
      ctys[i] = target;
    } else if (a.ty.kind === "bpchar" && target.kind === "text") {
      // bpchar → text strips the trailing spaces (bpchar.md §7), as a common type's conversion.
      rargs[i] = bpcharToText(rargs[i]!);
      ctys[i] = target;
    } else if (
      (a.ty.kind === "array" && target.kind === "array") ||
      isHostRegistered(a.ty) ||
      isHostRegistered(target)
    ) {
      // An array's elements convert to the target's element type: a registered implicit cast per
      // element (a host element), or the built-in element conversion, which charges nothing; a host
      // value converts through its registered implicit cast.
      rargs[i] = convertToCommon(reg, rargs[i]!, a.ty, target).out;
      ctys[i] = target;
    } else {
      // A value converting inside the call (an integer to a wider integer or to decimal, an f32 to
      // f64), as a concrete host slot converts it (arg-coercion.md §4 "Adoption").
      ctys[i] = target;
    }
  }
  const sigs = ctys.map((t) => (t.kind === "null" ? null : sigOfResolved(t)) ?? NO_SIG);
  const result = genericResult(fn, b, ctys);
  for (let i = 0; i < ctys.length; i++) tys[i] = ctys[i]!;
  return { sigs, ctys, result };
}

// arrayOfType is the array type over element type t. An array has no array type of its own (an array
// value carries its dimensions), so an array element is PostgreSQL's 42704.
export function arrayOfType(t: ResolvedType): ResolvedType {
  if (t.kind === "array") {
    throw engineError("undefined_object", `could not find array type for data type ${rtName(t)}`);
  }
  return { kind: "array", elem: t };
}

// genericResult is the result type a generic function's rule decides for a call whose arguments
// converted to ctys (null when matched exactly, whose rule reads no argument).
export function genericResult(
  fn: HostFuncEntry,
  b: GenericBinding | null,
  ctys: readonly ResolvedType[] | null,
): ResolvedType {
  const ak = fn.aggKernel;
  if (ak !== null && ak.resultPoly !== undefined && ctys !== null) {
    // An engine aggregate kernel's polymorphic result is the kernel's over the call's first argument
    // (array_agg stacks an array argument one dimension deeper, as PostgreSQL's array_agg(anyarray)
    // does).
    return bindAggregateKernel(ak, ctys[0]!)[1];
  }
  const r = fn.rule!;
  switch (r.kind) {
    case "fixed":
      return r.fixed.ctype ?? sigResolved(r.fixed.sig);
    case "sameAs":
      return ctys![r.arg]!;
    case "promoted": {
      let common: ResolvedType | null = null;
      const slots = fn.slots!;
      for (let i = 0; i < slots.length; i++) {
        if (slots[i]!.kind !== "family") continue;
        if (common === null) {
          common = ctys![i]!;
          continue;
        }
        const c = commonType(common, ctys![i]!);
        if (c === null) {
          throw engineError(
            "datatype_mismatch",
            `host function ${fn.name}: its family arguments have no common type`,
          );
        }
        common = c;
      }
      return common!;
    }
  }
  switch (r.poly) {
    case "anyelement":
    case "anyenum":
      return b!.elem!;
    case "anyarray":
      return arrayOfType(b!.elem!);
    case "anyrange":
      return b!.rng!;
    case "anycompatible":
      return b!.compat!;
    default:
      return arrayOfType(b!.compat!);
  }
}

// adoptUnknownTo types an unknown-typed argument as t (functions.md §9.1, PostgreSQL's polymorphic
// unknown rule): a bare string literal (literal) is read by t's input — a scalar's, a host type's, an
// array's, a range's or an enum's — a bare $N records the type, and a bare NULL becomes the NULL of t.
// A literal no input reads (an anonymous record) is 42804.
function adoptUnknownTo(
  scope: Scope,
  arg: Expr,
  literal: boolean,
  t: ResolvedType,
  node: RExpr,
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  if (literal) {
    const st = scalarOfResolved(t);
    if (st !== null) return resolve(scope, arg, st, ag, params);
    if (arg.kind !== "literal" || arg.literal.kind !== "text") {
      throw new Error("adoptUnknownTo over a non-literal");
    }
    const r = adaptStringLiteralToContainer(scope, arg.literal.text, exprLocation(arg), t, params);
    if (r === null) {
      throw engineError("datatype_mismatch", `cannot read an untyped literal as type ${rtName(t)}`);
    }
    return r;
  }
  let ct: ColType | null;
  if (t.kind === "host") {
    ct = hostColType(t.t);
  } else {
    const st = scalarOfResolved(t);
    ct = st !== null ? scalarColType(st) : containerParamType(scope, t);
    if (ct === null) {
      if (arg.kind === "param") {
        throw engineError(
          "indeterminate_datatype",
          `could not determine data type of parameter $${arg.index}`,
        );
      }
      return { node, type: t };
    }
  }
  if (arg.kind !== "param") return { node, type: t };
  return adoptUnknownArg(scope, arg, ct, node, params);
}

// scalarOfResolved is the built-in scalar of a resolved type, the json types included; null for a host
// type, a container, an enum or NULL.
function scalarOfResolved(t: ResolvedType): ScalarType | null {
  switch (t.kind) {
    case "host":
      return t.t.preloaded() ? t.t.scalar : null;
    default:
      return resolvedToScalar(t);
  }
}

// slotPairs is a host candidate's (category, preferred) pair per slot for the unknown-position
// narrowing (host-types.md §6.2, PostgreSQL's func_select_candidate): a concrete type's own pair, a
// family slot its parameter type's, an array or range slot its category (A, R), and a polymorphic slot
// PostgreSQL's pseudo-type category P.
export function slotPairs(slots: readonly HostSlot[]): CatPair[] {
  return slots.map((sl) => {
    if (slotPolymorphic(sl)) return { cat: "P", pref: false };
    if (sl.kind === "family") return typeCategory(familyParamType(sl.family)!);
    if (sl.ctype !== null) return typeCategory(sl.ctype);
    return sigCategory(sl.sig);
  });
}

// ---- the checked result of a generic call ----------------------------------------------------------

// checkGenericResult checks a generic call's kernel result against the type its rule decided for the
// call (extensibility.md §4.2 "A checked result"), recursively through an array's elements, a range's
// bounds and a composite's fields: a value of another kind is 22000, an integer outside its width
// 22003, a json or jsonpath text is read through its type's input, a host value is bound to its type's
// entry and an enum label to its type's. NULL is always valid.
export function checkGenericResult(fn: HostFuncEntry, out: Value, t: ResolvedType): Value {
  const v = checkValueOf(out, t);
  if (v === null) {
    throw engineError(
      "data_exception",
      `host function ${fn.name} returned a value not matching its result type ${rtName(t)}`,
    );
  }
  return v;
}

// checkValueOf is checkGenericResult's walk: the value to keep (rewritten when the check rewrote it:
// a host value rebound, an enum label made its type's, a jsonpath canonicalized, or a container
// holding one), or null for a value not of type t.
export function checkValueOf(v: Value, t: ResolvedType): Value | null {
  if (v.kind === "null") return v;
  switch (t.kind) {
    case "array": {
      if (v.kind !== "array") return null;
      checkArrayShape(v.dims, v.lbounds, v.elements.length, "existing");
      let elems: Value[] | null = null;
      for (let i = 0; i < v.elements.length; i++) {
        const el = v.elements[i]!;
        const c = checkValueOf(el, t.elem);
        if (c === null) return null;
        if (c !== el) {
          elems ??= v.elements.slice();
          elems[i] = c;
        }
      }
      return elems === null ? v : { ...v, elements: elems };
    }
    case "range": {
      if (v.kind !== "range") return null;
      // A range's bounds are of a built-in subtype, which no check rewrites.
      for (const bound of [v.lower, v.upper]) {
        if (bound !== null && checkValueOf(bound, t.elem) === null) return null;
      }
      return v;
    }
    case "composite": {
      if (v.kind !== "composite" || v.fields.length !== t.fields.length) return null;
      let out: Value[] | null = null;
      for (let i = 0; i < v.fields.length; i++) {
        const f = v.fields[i]!;
        const c = checkValueOf(f, t.fields[i]!.type);
        if (c === null) return null;
        if (c !== f) {
          out ??= v.fields.slice();
          out[i] = c;
        }
      }
      return out === null ? v : { kind: "composite", fields: out };
    }
    case "enum": {
      if (v.kind !== "enum") return null;
      const label = t.t.byLabel(v.e.label);
      return label === undefined ? null : { kind: "enum", e: label };
    }
  }
  const sig = sigOfResolved(t);
  if (sig === null) return null;
  if (v.kind === "host") {
    if (!sigIsHost(sig) || v.type !== sig.name) return null;
    return checkHostResult(sig, v);
  }
  if (!valueMatchesResult(v, sig)) return null;
  if (v.kind === "int" && !sigIsHost(sig) && !inRange(sig, v.int)) throw overflow(sig);
  return checkHostResult(sig, v);
}
