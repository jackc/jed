// The reserved component's scalar functions resolved through the host signature matcher
// (builtin-registration.md §7 step 6c item 3). Every catalog.toml function row an engine kernel
// implements is registered once per process through registerFunction's validation, naming its kernel
// (RESERVED_FUNCTION_ROWS, registerReservedFunctions); a call of one of those names is matched by the
// same passes as a host function's — the exact signature, the argument-coercion pass and the
// bare-string-literal retry — with the reserved registrations as the earliest tier (D1). A chosen
// reserved registration binds its kernel's built-in node, adopting its arguments as jed's functions
// always have (bindReservedCall). Mirrors impl/go/reserved_functions.go.

import type { Expr } from "./ast.ts";
import { ENGINE_KERNEL_BINDERS } from "./engine_kernel.ts";
import {
  type AggCtx,
  argFamily,
  familyMatches,
  familyParamType,
  type RExpr,
  type ResolvedType,
  resolvedToScalar,
} from "./executor.ts";
import { type HostFuncEntry, newHostFunction } from "./extension.ts";
import type { HostCallForm } from "./host_call_form.ts";
import { sigOfResolved, sigResolved } from "./host_resolve.ts";
import { type HostSig, sigEqual } from "./host_type.ts";
import { RESERVED_FUNCTION_ROWS } from "./kernels_gen.ts";
import type { ReservedTier } from "./reserved_tier.ts";
import { resolve } from "./resolve.ts";
import { type ParamTypes, resolvedTypeOf, type Scope } from "./scope.ts";
import type { ScalarType } from "./types.ts";

// RESERVED_TIER_RANK is the reserved tier's rank among a call's candidates: before every host
// component (rank 0 and up) and a database's definitions (D1 item 1).
export const RESERVED_TIER_RANK = Number.MIN_SAFE_INTEGER;

// registerReservedFunctions registers the reserved component's scalar functions (RESERVED_FUNCTION_ROWS,
// generated from catalog.toml and kernels.toml) through registerFunction's own validation, seeding
// (so a kernel not offered to a host may be named), and keeps the entries in tier t with their call
// forms by name and argument count: the process-wide registrations every environment shares
// (builtin-registration.md §7 step 6c items 2 and 3).
function registerReservedFunctions(t: ReservedTier): void {
  const entries: HostFuncEntry[] = [];
  for (const r of RESERVED_FUNCTION_ROWS) {
    entries.push(
      newHostFunction(
        entries,
        [],
        { name: r.name, argTypes: [...r.args], result: r.result, engineKernel: r.kernel },
        [],
        t,
        true,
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
  t.fnEntries = entries;
  t.fnEntriesNamed = named;
  t.fnForms = forms;
}

// scalarRegistrations is tier t's reserved scalar function registrations, in registration order,
// registered on first use: they are live for the rest of the process, so a process that never
// resolves through them does not keep them.
export function scalarRegistrations(t: ReservedTier): readonly HostFuncEntry[] {
  if (t.fnEntries === null) registerReservedFunctions(t);
  return t.fnEntries!;
}

// functionEntries is the ids (indexes into scalarRegistrations) of tier t's reserved scalar functions
// of name, in registration order.
export function functionEntries(t: ReservedTier, name: string): readonly number[] {
  scalarRegistrations(t);
  return t.fnEntriesNamed!.get(name) ?? NO_IDS;
}

const NO_IDS: readonly number[] = [];
const NO_FORMS: readonly HostCallForm[] = [];

// functionForms is the call forms of tier t's reserved scalar functions of name that take nargs
// arguments positionally, in registration order, each of the reserved tier: shared, built once with
// the registrations (the caller must not modify the list).
export function functionForms(
  t: ReservedTier,
  name: string,
  nargs: number,
): readonly HostCallForm[] {
  scalarRegistrations(t);
  return t.fnForms!.get(name)?.[nargs] ?? NO_FORMS;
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
// a family slot any of its members, an exact slot its own type.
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
  for (let i = 0; i < tys.length; i++) {
    const sl = e.slots === null ? null : e.slots[i]!;
    if (sl !== null && sl.kind === "family") {
      if (!familyMatches(sl.family, tys[i]!)) return false;
      continue;
    }
    const o = own[i] ?? null;
    if (o === null || !sigEqual(o, sl === null ? e.argTypes[i]! : sl.sig)) return false;
  }
  return true;
}

// slotFamilyName is the catalog family reserved function e's slot i stands for: a family slot's
// family, an exact slot's type's.
function slotFamilyName(e: HostFuncEntry, i: number): string | null {
  if (e.slots !== null) {
    const sl = e.slots[i]!;
    if (sl.kind === "family") return sl.family;
    return argFamily(sigResolved(sl.sig));
  }
  return argFamily(sigResolved(e.argTypes[i]!));
}

// bindReservedCall binds a call of reserved function e to its kernel's built-in node, over the
// resolved arguments rargs of types tys (after the matcher's conversions). An unknown-typed argument
// first adopts its slot's family (functions.md §9.1): a bare $N, or a bare string literal marked in
// literals, is resolved again with that family's type (recording a $N's type, input-converting a
// literal); a bare NULL stays a NULL node of that type. The kernel's binder then builds the node at
// the argument types and the result type e's rule decides, as the registration's kernel computes it
// (builtin-registration.md §7 step 6c item 3).
export function bindReservedCall(
  scope: Scope,
  name: string,
  e: HostFuncEntry,
  args: Expr[],
  rargs: RExpr[],
  tys: ResolvedType[],
  literals: boolean[] | null,
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  for (let i = 0; i < tys.length; i++) {
    const literal = literals !== null && literals[i]!;
    if (tys[i]!.kind !== "null" && !literal) continue;
    const fam = slotFamilyName(e, i);
    const st = fam === null ? null : familyParamType(fam);
    if (st === null) continue;
    if (literal || args[i]!.kind === "param") {
      const r = resolve(scope, args[i]!, st, ag, params);
      rargs[i] = r.node;
      tys[i] = r.type;
    } else {
      tys[i] = resolvedTypeOf(st);
    }
  }
  // date_part('epoch', …) is immutable even over a timestamptz (index-dependencies.md).
  const epoch =
    name === "date_part" &&
    rargs[0]?.kind === "constText" &&
    rargs[0].value.toLowerCase() === "epoch";
  params.nonimmutable ||= e.volatility !== "immutable" && !epoch;
  params.attemptUnsafe ||= e.volatility === "volatile";
  const result = reservedResult(e, tys);
  const k = e.ekernel!;
  const node = ENGINE_KERNEL_BINDERS.get(k.name)!({
    k,
    args: rargs,
    tys,
    lhs: null,
    rhs: null,
    elem: null,
    result,
    scope,
    params,
  });
  return { node, type: resolvedTypeOf(result) };
}

// reservedResult is the result type reserved function e decides over argument types tys: its fixed
// type, or its rule's (promoted, same_as_input) over the arguments.
export function reservedResult(e: HostFuncEntry, tys: readonly ResolvedType[]): ScalarType {
  const rule = e.rule;
  if (rule === null) return e.result as ScalarType;
  switch (rule.kind) {
    case "promoted":
      for (let i = 0; i < e.slots!.length; i++) {
        if (e.slots![i]!.kind === "family") return resolvedToScalar(tys[i]!)!;
      }
      break;
    case "sameAs":
      return resolvedToScalar(tys[rule.arg]!)!;
    case "fixed":
      return rule.fixed.sig as ScalarType;
  }
  return e.result as ScalarType;
}
