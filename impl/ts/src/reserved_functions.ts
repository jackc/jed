// The reserved component's scalar functions resolved through the host signature matcher
// (builtin-registration.md §7 step 6c item 3). Every catalog.toml function row an engine kernel
// implements is registered once per process through registerFunction's validation, naming its kernel
// (RESERVED_FUNCTION_ROWS, registerReservedFunctions); a call of one of those names is matched by the
// same passes as a host function's — the exact signature, the argument-coercion pass and the
// bare-string-literal retry — with the reserved registrations as the earliest tier (D1). A chosen
// reserved registration binds its kernel's built-in node, adopting its arguments as jed's functions
// always have (bindReservedCall). Mirrors impl/go/reserved_functions.go.

import type { Expr } from "./ast.ts";
import { ENGINE_KERNEL_BINDERS, type KernelCall } from "./engine_kernel.ts";
import { atPosition, engineError } from "./errors.ts";
import {
  type AggCtx,
  catalogSlotOf,
  coerceCompatibleArg,
  elemScalarHint,
  familyParamScalar,
  materializeLiterals,
  matchPoly,
  noFuncOverload,
  polyResultType,
  polyUnknownElem,
  type RExpr,
  type ResolvedType,
  resolvedToScalar,
  resolvedTypeEqual,
  slotMatches,
  slotParamType,
  valueToRExpr,
} from "./executor.ts";
import { type HostFuncEntry, newHostFunction } from "./extension.ts";
import {
  addCallForm,
  callForm,
  formIdentity,
  type HostCallForm,
  namedCall,
  paramOf,
  slotType,
} from "./host_call_form.ts";
import { reservedOf, sigOfResolved, sigResolved } from "./host_resolve.ts";
import { type HostSlotKind, signatureSlots, slotPolymorphic } from "./host_signature.ts";
import { jsonbIn } from "./json.ts";
import { type HostSig, sigEqual } from "./host_type.ts";
import { adoptContainerParam } from "./kernels.ts";
import { RESERVED_FUNCTION_ROWS, RESERVED_SET_FUNCTION_ROWS } from "./kernels_gen.ts";
import type { ReservedTier } from "./reserved_tier.ts";
import { hintSensitive, resolve } from "./resolve.ts";
import { type ParamTypes, resolvedTypeOf, type Scope } from "./scope.ts";
import type { ScalarType } from "./types.ts";
import type { Value } from "./value.ts";

// RESERVED_TIER_RANK is the reserved tier's rank among a call's candidates: before every host
// component (rank 0 and up) and a database's definitions (D1 item 1).
export const RESERVED_TIER_RANK = Number.MIN_SAFE_INTEGER;

// ReservedFuncs is one kind of the reserved component's function registrations — the scalar ones or
// the set-returning ones (D10: a name has one kind) — in registration order, with the indexes a
// call's resolution reads: named indexes them by name, forms holds their call forms by name and then
// argument count. notation holds each name with a registration taking a call beyond its parameter
// count as written — a VARIADIC parameter or defaults (extensibility.md §4.2.7) — whose call forms
// are built per call shape (callForms) and memoized in memo (positional calls) and memoKw (the
// VARIADIC keyword on the last argument), by name and then argument count: a pure function of the
// key, filled lazily, never iterated. Built once per process, on first use (scalarFns, setFns), and
// shared by every environment, never copied.
export interface ReservedFuncs {
  readonly entries: HostFuncEntry[];
  readonly named: Map<string, number[]>;
  readonly forms: Map<string, HostCallForm[][]>;
  readonly notation: Set<string>;
  readonly memo: Map<string, (readonly HostCallForm[] | undefined)[]>;
  readonly memoKw: Map<string, (readonly HostCallForm[] | undefined)[]>;
}

// ReservedRow is a generated reserved registration (RESERVED_FUNCTION_ROWS,
// RESERVED_SET_FUNCTION_ROWS) as loadReservedFuncs reads it.
interface ReservedRow {
  readonly name: string;
  readonly args: readonly string[];
  readonly result: string;
  readonly kernel: string;
  readonly paramNames?: readonly string[];
  readonly variadic?: boolean;
  readonly defaults?: readonly string[];
  readonly columns?: readonly { readonly name: string; readonly type: string }[];
}

// loadReservedFuncs registers the generated rows (RESERVED_FUNCTION_ROWS, or with engineSet the
// set-returning RESERVED_SET_FUNCTION_ROWS) through registerFunction's own validation, seeding (so a
// kernel not offered to a host may be named), and indexes the entries with their call forms by name
// and argument count: the process-wide registrations every environment shares
// (builtin-registration.md §7 step 6c items 2–4).
function loadReservedFuncs(
  t: ReservedTier,
  rows: readonly ReservedRow[],
  engineSet: boolean,
): ReservedFuncs {
  const entries: HostFuncEntry[] = [];
  for (const r of rows) {
    entries.push(
      newHostFunction(
        entries,
        [],
        {
          name: r.name,
          argTypes: [...r.args],
          result: r.result,
          engineKernel: r.kernel,
          paramNames: r.paramNames === undefined ? undefined : [...r.paramNames],
          variadic: r.variadic,
          defaults: r.defaults?.map((lit, i) =>
            reservedDefault(r.args[r.args.length - r.defaults!.length + i]!, lit),
          ),
          columns: r.columns?.map((c) => ({ name: c.name, type: c.type })),
        },
        [],
        t,
        true,
        engineSet,
      ),
    );
  }
  const named = new Map<string, number[]>();
  const forms = new Map<string, HostCallForm[][]>();
  entries.forEach((e, id) => {
    const ids = named.get(e.name);
    if (ids === undefined) named.set(e.name, [id]);
    else ids.push(id);
    let byArity = forms.get(e.name);
    if (byArity === undefined) {
      byArity = [];
      forms.set(e.name, byArity);
    }
    const n = e.argTypes.length;
    while (byArity.length <= n) byArity.push([]);
    byArity[n]!.push({
      id,
      argTypes: e.argTypes,
      gen: e.generic() ? e : null,
      params: null,
      nvargs: 0,
      ndargs: 0,
      ambiguous: false,
      variadicKw: false,
      tier: RESERVED_TIER_RANK,
      entry: e,
    });
  });
  const notation = new Set<string>();
  for (const e of entries) {
    if (e.variadic || e.defaults.length > 0) notation.add(e.name);
  }
  return { entries, named, forms, notation, memo: new Map(), memoKw: new Map() };
}

// scalarFns is tier t's reserved scalar function registrations, registered on first use: they are
// live for the rest of the process, so a process that never resolves through them does not keep
// them.
export function scalarFns(t: ReservedTier): ReservedFuncs {
  t.fns ??= loadReservedFuncs(t, RESERVED_FUNCTION_ROWS, false);
  return t.fns;
}

// setFns is tier t's reserved set-returning function registrations, registered on first use.
export function setFns(t: ReservedTier): ReservedFuncs {
  t.sets ??= loadReservedFuncs(t, RESERVED_SET_FUNCTION_ROWS, true);
  return t.sets;
}

// reservedDefault is a reserved registration's default (catalog.toml arg_defaults, generated): the
// literal lit read as a value of its parameter's type typ — true / false for a boolean, a quoted
// string by the type's input (text, jsonb). Registering the default checks it against the type
// (resolveCallNotation); a literal no rule here reads is a bug.
function reservedDefault(typ: string, lit: string): Value {
  if (typ === "boolean" && (lit === "true" || lit === "false")) {
    return { kind: "bool", value: lit === "true" };
  }
  if (lit.length >= 2 && lit.startsWith("'") && lit.endsWith("'")) {
    const str = lit.slice(1, -1).replaceAll("''", "'");
    switch (typ) {
      case "text":
        return { kind: "text", text: str };
      case "jsonb":
        return { kind: "jsonb", node: jsonbIn(str) };
    }
  }
  throw new Error(`BUG: reserved default ${lit} of type ${typ} is not read`);
}

// scalarRegistrations is tier t's reserved scalar function registrations, in registration order
// (scalarFns).
export function scalarRegistrations(t: ReservedTier): readonly HostFuncEntry[] {
  return scalarFns(t).entries;
}

// functionEntries is the ids (indexes into scalarRegistrations) of tier t's reserved scalar functions
// of name, in registration order.
export function functionEntries(t: ReservedTier, name: string): readonly number[] {
  return scalarFns(t).named.get(name) ?? NO_IDS;
}

const NO_IDS: readonly number[] = [];
const NO_FORMS: readonly HostCallForm[] = [];

// functionParamNames is the parameter names of tier t's reserved scalar function name's registration
// that declares them (make_date's year, month, day), null when none does.
export function functionParamNames(t: ReservedTier, name: string): readonly string[] | null {
  const r = scalarFns(t);
  for (const id of r.named.get(name) ?? NO_IDS) {
    const names = r.entries[id]!.paramNames;
    if (names !== null) return names;
  }
  return null;
}

// functionForms is the call forms of tier t's reserved scalar functions of name that take nargs
// arguments positionally, in registration order, each of the reserved tier: shared, built once with
// the registrations (the caller must not modify the list).
export function functionForms(
  t: ReservedTier,
  name: string,
  nargs: number,
): readonly HostCallForm[] {
  return scalarFns(t).forms.get(name)?.[nargs] ?? NO_FORMS;
}

// callForms is the call forms in which tier t's reserved scalar functions of name take a call
// (reservedCallForms over scalarFns).
export function callForms(
  t: ReservedTier,
  name: string,
  nargs: number,
  names: readonly (string | null)[] | null,
  variadicKw: boolean,
): readonly HostCallForm[] {
  return reservedCallForms(scalarFns(t), name, nargs, names, variadicKw);
}

// reservedCallForms is the call forms in which the reserved functions r of name take a call of nargs
// arguments (names[k] the k-th argument's name, null when positional, names null for a positional
// call; variadicKw the VARIADIC keyword on the last), as callForms expands a host function's
// (extensibility.md §4.2.7): a VARIADIC registration's spread or keyword form, a registration's
// defaults, its named notation. A form that is not its registration's parameters as written carries a
// call-order copy of the registration (entry), whose id is the registration's; bindReservedCall lays
// its arguments back out. Each form is of the reserved tier. Shared when positional (the caller must
// not modify the list).
export function reservedCallForms(
  r: ReservedFuncs,
  name: string,
  nargs: number,
  names: readonly (string | null)[] | null,
  variadicKw: boolean,
): readonly HostCallForm[] {
  const named = names !== null && namedCall(names);
  if (!named && !variadicKw && !r.notation.has(name)) {
    return r.forms.get(name)?.[nargs] ?? NO_FORMS;
  }
  if (named) return buildCallForms(r, name, nargs, names, true, variadicKw);
  const memo = variadicKw ? r.memoKw : r.memo;
  let byArity = memo.get(name);
  if (byArity === undefined) {
    byArity = [];
    memo.set(name, byArity);
  }
  let forms = byArity[nargs];
  if (forms === undefined) {
    forms = buildCallForms(r, name, nargs, null, false, variadicKw);
    byArity[nargs] = forms;
  }
  return forms;
}

// buildCallForms is reservedCallForms over the registrations of name.
function buildCallForms(
  r: ReservedFuncs,
  name: string,
  nargs: number,
  names: readonly (string | null)[] | null,
  named: boolean,
  variadicKw: boolean,
): HostCallForm[] {
  const out: HostCallForm[] = [];
  for (const id of r.named.get(name) ?? NO_IDS) {
    const e = r.entries[id]!;
    const form = callForm(e, id, nargs, names, named, variadicKw);
    if (form === null) continue;
    form.tier = RESERVED_TIER_RANK;
    if (formIdentity(form)) {
      form.entry = e;
    } else {
      // The registration in call order: its slots (a generic form's) and argument types as the
      // call's arguments reach them.
      const g = form.gen ?? e;
      const copy = g.withSigs([...form.argTypes], g.result, g.slots, g.rule);
      form.entry = copy;
      if (form.gen !== null) form.gen = copy;
    }
    addCallForm(out, form);
  }
  return out;
}

// layoutReservedArgs lays a non-identity form's call-order arguments (rargs, of types tys) back out
// in its registration decl's declared parameter order: a named argument at its parameter, an omitted
// parameter's default as a constant of its type. A VARIADIC "any" spread is already its parameters'
// order, each spread argument its own (extensibility.md §4.2.8).
function layoutReservedArgs(
  decl: HostFuncEntry,
  form: HostCallForm,
  rargs: RExpr[],
  tys: ResolvedType[],
): { rargs: RExpr[]; tys: ResolvedType[] } {
  if (form.nvargs > 0) {
    if (!decl.variadicAny) {
      throw new Error(`BUG: reserved function ${decl.name} spreads into a VARIADIC array`);
    }
    return { rargs, tys };
  }
  const arity = decl.argTypes.length;
  const out = new Array<RExpr | null>(arity).fill(null);
  const otys = new Array<ResolvedType>(arity);
  for (let k = 0; k < rargs.length; k++) {
    const p = paramOf(form, k);
    out[p] = rargs[k]!;
    otys[p] = tys[k]!;
  }
  const slots = signatureSlots(decl);
  const first = arity - decl.defaults.length;
  for (let p = 0; p < arity; p++) {
    if (out[p] !== null) continue;
    out[p] = valueToRExpr(decl.defaults[p - first]!);
    otys[p] = slotType(slots[p]!);
  }
  return { rargs: out as RExpr[], tys: otys };
}

// reservedExactForm is the first reserved form whose every slot is its argument's type as written, a
// family slot any member's: the exact step of the matcher over the reserved tier, which precedes
// every host form's (a tie goes to the earliest tier, D1 item 2). -1 when none.
export function reservedExactForm(
  forms: readonly HostCallForm[],
  tys: readonly ResolvedType[],
): number {
  if (forms.length === 0) return -1;
  const own = ownSigs(tys);
  for (let k = 0; k < forms.length; k++) {
    const e = forms[k]!.entry;
    if (e !== undefined && admitsExactly(e, tys, own)) return k;
  }
  return -1;
}

// entryAdmitsExactly reports whether function e's slots each admit the type of tys at no conversion:
// a family slot any of its members, an exact slot its own type, a polymorphic slot a typed argument
// of its kind, the slots binding one type variable (matchPoly; lower(anyrange), §7 step 6c item 4).
export function entryAdmitsExactly(e: HostFuncEntry, tys: readonly ResolvedType[]): boolean {
  return admitsExactly(e, tys, ownSigs(tys));
}

// ownSigs is each argument type's own signature type, null for a NULL (unknown-typed) argument or one
// no signature names.
function ownSigs(tys: readonly ResolvedType[]): (HostSig | null)[] {
  return tys.map((t) => (t.kind === "null" ? null : sigOfResolved(t)));
}

// admitsExactly is entryAdmitsExactly over the arguments' own signature types own (ownSigs).
function admitsExactly(
  e: HostFuncEntry,
  tys: readonly ResolvedType[],
  own: readonly (HostSig | null)[],
): boolean {
  if (e.argTypes.length !== tys.length) return false;
  let poly = 0;
  for (let i = 0; i < tys.length; i++) {
    const sl = e.slots === null ? null : e.slots[i]!;
    if (sl !== null && sl.kind === "family") {
      if (!slotMatches(sl.family, tys[i]!)) return false;
      continue;
    }
    if (sl !== null && slotPolymorphic(sl)) {
      if (!polySlotAdmits(sl.kind, tys[i]!)) return false;
      if (sl.kind !== "any") poly++;
      continue;
    }
    if (sl !== null && sl.ctype !== null) {
      // A fixed container slot (jsonb_set's text[] path): its own type.
      if (!resolvedTypeEqual(sl.ctype, tys[i]!)) return false;
      continue;
    }
    const o = own[i] ?? null;
    if (o === null || !sigEqual(o, sl === null ? e.argTypes[i]! : sl.sig)) return false;
  }
  if (poly > 1) return matchPoly(entryFamilies(e), tys as ResolvedType[]).matched;
  return true;
}

// hasPolySlot reports a reserved function with a polymorphic slot binding a type variable ("any"
// binds none: each of its arguments is of its own type).
function hasPolySlot(e: HostFuncEntry): boolean {
  return e.slots?.some((sl) => slotPolymorphic(sl) && sl.kind !== "any") === true;
}

// polySlotAdmits reports a typed argument of type t of a polymorphic slot's kind: a range for
// anyrange, an array for anyarray, an enum for anyenum, any type for anyelement.
function polySlotAdmits(k: HostSlotKind, t: ResolvedType): boolean {
  switch (k) {
    case "anyrange":
      return t.kind === "range";
    case "anyarray":
    case "anycompatiblearray":
      return t.kind === "array";
    case "anyenum":
      return t.kind === "enum";
    default:
      return t.kind !== "null";
  }
}

// entryFamilies is reserved function e's slots as catalog slots (matchPoly's spelling): a
// polymorphic slot's pseudo-type, another slot's catalog slot (a concrete registration's, its
// argument types').
export function entryFamilies(e: HostFuncEntry): string[] {
  if (e.slots === null) return e.argTypes.map((_, i) => slotCatalogName(e, i) ?? "");
  return e.slots.map((sl, i) => (slotPolymorphic(sl) ? sl.kind : (slotCatalogName(e, i) ?? "")));
}

// settleReservedPoly binds reserved function e's polymorphic slots over the call's arguments (args,
// resolved as rargs of types tys, both rewritten) as the polymorphic built-ins always have
// (functions.md §9.1): the typed arguments bind the type variable (matchPoly); an unknown one — a bare
// NULL, an untyped $N or a bare string literal a slot does not take as text (range_merge(r,
// '[1,2)')) — then adopts the bound type, and with none bound the call is 42804 (polyUnknownElem). It
// returns the element type.
function settleReservedPoly(
  scope: Scope,
  name: string,
  e: HostFuncEntry,
  args: Expr[],
  rargs: RExpr[],
  tys: ResolvedType[],
  ag: AggCtx,
  params: ParamTypes,
): ResolvedType {
  adaptPolyConstants(scope, e, args, rargs, tys, ag, params);
  const slots = e.slots!;
  const fams = entryFamilies(e);
  let literal: boolean[] | null = null;
  for (let i = 0; i < slots.length; i++) {
    const sl = slots[i]!;
    if (!slotPolymorphic(sl) || tys[i]!.kind === "null" || polySlotAdmits(sl.kind, tys[i]!)) {
      continue;
    }
    const a = args[i]!;
    if (a.kind === "literal" && a.literal.kind === "text") {
      literal ??= new Array<boolean>(tys.length).fill(false);
      literal[i] = true;
      tys[i] = { kind: "null" };
    }
  }
  // The polymorphic slots alone bind the type variable; a family slot's unknown argument adopts its
  // family afterwards (bindReservedCall).
  const pfams: string[] = [];
  const ptys: ResolvedType[] = [];
  for (let i = 0; i < slots.length; i++) {
    if (slotPolymorphic(slots[i]!)) {
      pfams.push(fams[i]!);
      ptys.push(tys[i]!);
    }
  }
  const m = matchPoly(pfams, ptys);
  if (!m.matched) throw noFuncOverload(name);
  // No argument names an enum: as PostgreSQL's enum_first(unknown), no function matches.
  if (m.elem === null && slots.some((sl) => sl.kind === "anyenum")) throw noFuncOverload(name);
  const elem = polyUnknownElem(scope, args, fams, m.elem, rargs, tys, params);
  if (literal !== null) {
    for (let i = 0; i < literal.length; i++) {
      if (!literal[i]) continue;
      const a = args[i]!;
      const kind = slots[i]!.kind;
      if (kind === "anyenum" && elem.kind === "enum" && a.kind === "literal") {
        // A label beside an enum argument reads as that enum (enum.md §6).
        const text = a.literal.kind === "text" ? a.literal.text : "";
        rargs[i] = { kind: "constEnum", value: atPosition(a.loc, () => elem.t.parse(text)) };
        tys[i] = elem;
        continue;
      }
      let bound: ResolvedType;
      if (kind === "anyrange") bound = { kind: "range", elem };
      else if (kind === "anyarray" || kind === "anycompatiblearray")
        bound = { kind: "array", elem };
      else throw noFuncOverload(name);
      const r = adoptContainerParam(scope, a, bound, params);
      if (r === null) throw noFuncOverload(name);
      rargs[i] = r.node;
      tys[i] = r.type;
    }
  }
  // An anycompatible argument converts to the common type (array_append(i64[], 2.5) is a decimal[]),
  // as the polymorphic built-ins always have (array-functions.md §2.1).
  for (let i = 0; i < rargs.length; i++) {
    rargs[i] = coerceCompatibleArg(rargs[i]!, tys[i]!, fams[i]!, elem);
  }
  return elem;
}

// adaptPolyConstants re-resolves the constants in reserved function e's element and array slots (a
// numeric literal, an ARRAY[…] of them) at the element type of its first array argument, as the
// polymorphic built-ins always have (array-functions.md §2.1): array_append(f64[], 2) appends a float,
// array_cat(f64[], ARRAY[1, 2]) concatenates floats. A bare $N or string literal keeps its own
// adoption (settleReservedPoly).
function adaptPolyConstants(
  scope: Scope,
  e: HostFuncEntry,
  args: Expr[],
  rargs: RExpr[],
  tys: ResolvedType[],
  ag: AggCtx,
  params: ParamTypes,
): void {
  const slots = e.slots!;
  let hint: ScalarType | null = null;
  for (let i = 0; i < slots.length; i++) {
    const k = slots[i]!.kind;
    const t = tys[i]!;
    if ((k === "anyarray" || k === "anycompatiblearray") && t.kind === "array") {
      hint = elemScalarHint(t.elem);
      break;
    }
  }
  if (hint === null) return;
  for (let i = 0; i < slots.length; i++) {
    const k = slots[i]!.kind;
    const a = args[i]!;
    const element = k === "anyelement" || k === "anycompatible";
    const array = k === "anyarray" || k === "anycompatiblearray";
    if (
      !(element || array) ||
      a.kind === "param" ||
      !hintSensitive(a) ||
      (a.kind === "literal" && a.literal.kind === "text")
    ) {
      continue;
    }
    const r = resolve(scope, a, hint, ag, params);
    rargs[i] = r.node;
    tys[i] = r.type;
  }
}

// slotCatalogName is the catalog slot reserved function e's slot i stands for: a family slot's
// family, an exact slot's type's (catalogSlotOf: a role type's group, a non-role type's name); null
// for a polymorphic slot, which an unknown argument does not adopt a type of.
function slotCatalogName(e: HostFuncEntry, i: number): string | null {
  if (e.slots !== null) {
    const sl = e.slots[i]!;
    if (sl.kind === "family") return sl.family;
    if (slotPolymorphic(sl)) return null;
    return catalogSlotOf(sigResolved(sl.sig));
  }
  return catalogSlotOf(sigResolved(e.argTypes[i]!));
}

// bindReservedCall binds a call of a reserved function's form to its kernel's built-in node, over the
// resolved arguments rargs of types tys (after the matcher's conversions). An unknown-typed argument
// first adopts its slot's family (functions.md §9.1): a bare $N, or a bare string literal marked in
// literals, is resolved again with that family's type (recording a $N's type, input-converting a
// literal); a bare NULL stays a NULL node of that type. The kernel's binder then builds the node at
// the argument types and the result type the registration's rule decides, as its kernel computes it
// (builtin-registration.md §7 step 6c item 3). A form that is not its registration's parameters as
// written (a VARIADIC spread, a default, named notation) is bound over its call-order copy and its
// arguments laid back out in declared order for the kernel (layoutReservedArgs); a VARIADIC "any"
// parameter given the VARIADIC keyword (variadic) must be passed an array (42804).
export function bindReservedCall(
  scope: Scope,
  name: string,
  form: HostCallForm,
  args: Expr[],
  rargs: RExpr[],
  tys: ResolvedType[],
  literals: boolean[] | null,
  ag: AggCtx,
  params: ParamTypes,
  variadic: boolean,
): { node: RExpr; type: ResolvedType } {
  const fns = scalarFns(reservedOf(scope));
  const s = settleReservedCall(
    scope,
    name,
    form,
    fns,
    args,
    rargs,
    tys,
    literals,
    ag,
    params,
    variadic,
  );
  return { node: ENGINE_KERNEL_BINDERS.get(s.call.k.name)!(s.call), type: s.type };
}

// settleReservedCall is bindReservedCall up to its kernel's binder, for a registration of fns: the
// unknown arguments adopted, the statement's flags noted from the registration's volatility, the
// result type decided and the arguments laid out in declared order — the kernel call to bind and the
// call's result type. A set-returning registration's call binds its set kernel from it
// (reserved_set_functions.ts bindReservedSet).
export function settleReservedCall(
  scope: Scope,
  name: string,
  form: HostCallForm,
  fns: ReservedFuncs,
  args: Expr[],
  rargs: RExpr[],
  tys: ResolvedType[],
  literals: boolean[] | null,
  ag: AggCtx,
  params: ParamTypes,
  variadic: boolean,
): { call: KernelCall; type: ResolvedType } {
  const e = form.entry!;
  if (variadic && e.variadicAny && (tys.length === 0 || tys[tys.length - 1]!.kind !== "array")) {
    throw engineError("datatype_mismatch", "VARIADIC argument must be an array");
  }
  let elem: ResolvedType | null = null;
  if (hasPolySlot(e)) {
    // The polymorphic binding reads the arguments' nodes (adaptPolyConstants, polyUnknownElem).
    materializeLiterals(args, rargs);
    elem = settleReservedPoly(scope, name, e, args, rargs, tys, ag, params);
  }
  for (let i = 0; i < tys.length; i++) {
    const literal = literals !== null && literals[i]!;
    if (tys[i]!.kind !== "null" && !literal) continue;
    const ct = e.slots === null ? null : e.slots[i]!.ctype;
    if (ct !== null) {
      // A fixed container slot (jsonb_set's text[] path): a bare $N or string literal adopts its
      // type through the container's input, a bare NULL is a NULL of it.
      if (args[i]!.kind === "param" || literal) {
        const r = adoptContainerParam(scope, args[i]!, ct, params);
        if (r !== null) {
          rargs[i] = r.node;
          tys[i] = r.type;
          continue;
        }
      }
      tys[i] = ct;
      continue;
    }
    const fam = slotCatalogName(e, i);
    if (fam === null) continue;
    const st = familyParamScalar(fam);
    if (st === null) {
      // A non-role built-in type's slot (uuid, bytea): the argument adopts the entry, as an unknown
      // argument adopts a host type (builtin-registration.md §3.6 item 5, §7 step 6c item 6b).
      const ft = slotParamType(fam);
      if (ft === null) continue;
      const r =
        literal || args[i]!.kind === "param"
          ? adoptContainerParam(scope, args[i]!, ft, params)
          : null;
      if (r !== null) rargs[i] = r.node;
      tys[i] = r?.type ?? ft;
      continue;
    }
    if (literal || args[i]!.kind === "param") {
      const r = resolve(scope, args[i]!, st, ag, params);
      rargs[i] = r.node;
      tys[i] = r.type;
    } else {
      tys[i] = resolvedTypeOf(st);
    }
  }
  // A bare string literal no slot read by its own input above is the text constant it is as
  // written (resolveMatchedArgs held it unresolved).
  materializeLiterals(args, rargs);
  // date_part('epoch', …) is immutable even over a timestamptz (index-dependencies.md).
  const epoch =
    name === "date_part" &&
    rargs[0]?.kind === "constText" &&
    rargs[0].value.toLowerCase() === "epoch";
  params.nonimmutable ||= e.volatility !== "immutable" && !epoch;
  params.attemptUnsafe ||= e.volatility === "volatile";
  // The result: a polymorphic one is the type its slots bind (lower(anyrange) → the element type), a
  // fixed container one the registration's own type (string_to_array → text[], i64range(lo, hi)),
  // another its type or its rule's over the call-order arguments.
  const rule = e.rule;
  let rt: ResolvedType;
  let result: ScalarType | null;
  if (rule !== null && rule.kind === "poly") {
    rt = polyResultType(rule.poly, elem);
    result = resolvedToScalar(rt);
  } else if (rule !== null && rule.kind === "fixed" && rule.fixed.ctype !== null) {
    rt = rule.fixed.ctype;
    result = null;
  } else {
    rt = reservedResult(e, tys);
    // A scalarless built-in result (uuid, bytea: builtin-registration.md §3.6 item 5) has no scalar:
    // the node's type is its entry, rt.
    result = resolvedToScalar(rt);
  }
  let kargs = rargs;
  let ktys: readonly ResolvedType[] = tys;
  if (!formIdentity(form)) {
    const laid = layoutReservedArgs(fns.entries[form.id]!, form, rargs, tys);
    kargs = laid.rargs;
    ktys = laid.tys;
  }
  const call: KernelCall = {
    k: e.ekernel!,
    args: kargs,
    tys: ktys,
    lhs: null,
    rhs: null,
    elem: null,
    result,
    scope,
    params,
    variadic,
  };
  return { call, type: rt };
}

// reservedResult is the result type reserved function e decides over argument types tys: its fixed
// type (a scalar member's, or a scalarless built-in's entry), or its rule's (promoted,
// same_as_input) over the arguments.
export function reservedResult(e: HostFuncEntry, tys: readonly ResolvedType[]): ResolvedType {
  const rule = e.rule;
  if (rule === null) return sigResolved(e.result!);
  switch (rule.kind) {
    case "promoted":
      for (let i = 0; i < e.slots!.length; i++) {
        if (e.slots![i]!.kind === "family") return resolvedTypeOf(resolvedToScalar(tys[i]!)!);
      }
      break;
    case "sameAs":
      return resolvedTypeOf(resolvedToScalar(tys[rule.arg]!)!);
    case "fixed":
      return sigResolved(rule.fixed.sig!);
  }
  return sigResolved(e.result!);
}
