// A host function's call notation (spec/design/builtin-registration.md §3.1 item 4; extensibility.md
// §4.2.7): named parameters, defaults for trailing parameters, and a VARIADIC last parameter, with
// PostgreSQL's rules. A call is matched against each function of its name as PostgreSQL's
// FuncnameGetCandidates expands a pg_proc row: the function becomes a CALL FORM — its parameter slots
// in the call's argument order, a spread variadic parameter repeated once per trailing argument as its
// element slot, the parameters the call omits left to their defaults — and the forms are scored with
// the built-in rows by the argument-coercion pass exactly as plain host functions are
// (arg-coercion.md §4). The chosen form is then laid back out in declared parameter order
// (finishHostCall): the defaults as constants, the spread arguments collected into an array.
// Mirrors impl/go/host_call_form.go.

import type { FuncKind } from "./host_aggregate.ts";
import { noteSetResult } from "./host_srf.ts";
import type { Expr } from "./ast.ts";
import { engineError, type EngineError } from "./errors.ts";
import {
  ambiguousFuncOverload,
  type FuncCallArgs,
  noFuncOverload,
  type RExpr,
  type ResolvedType,
  valueToRExpr,
} from "./executor.ts";
import type { CallNotation, HostFuncEntry, HostFunctions, HostFunctionSpec } from "./extension.ts";
import { FUNCTION_NO_MATCH } from "./error_hint.ts";
import {
  completeHostCall,
  genericHostCallNode,
  hostCallNode,
  hostRegistryOf,
  noteHostCall,
  sigOfResolved,
  sigResolved,
} from "./host_resolve.ts";
import {
  arrayOfType,
  checkValueOf,
  type GenericCall,
  type HostResultRule,
  type HostSlot,
  NO_SIG,
  remapSlot,
  signatureSlots,
  slotName,
  slotPolymorphic,
} from "./host_signature.ts";
import { type HostOperatorEntry, type HostSig, type HostTypeEntry, sigName } from "./host_type.ts";
import { ownCallInfo } from "./host_typeinfo.ts";
import { ParamTypes, type Scope } from "./scope.ts";
import type { Value } from "./value.ts";
import { coerceDomainArgs, resolveFuncDefault } from "./funcdef.ts";

// resolveCallNotation validates a host function's parameter names, defaults and VARIADIC marking at
// registration (newHostFunction), as PostgreSQL's CREATE FUNCTION does: 42P13 for a name count that
// is not the parameter count, a name used twice, more defaults than parameters, a VARIADIC parameter
// that is neither an array nor "any" (or no parameter at all), or a same_as_input result naming a
// VARIADIC "any" parameter; 0A000 for a default of a family or polymorphic parameter; 42804 for a
// default that is no value of its parameter's type.
export function resolveCallNotation(
  spec: HostFunctionSpec,
  sig: {
    slots: readonly HostSlot[] | null;
    argTypes: readonly HostSig[];
    rule: HostResultRule | null;
  },
): CallNotation {
  const name = spec.name;
  const invalid = (msg: string): EngineError =>
    engineError("invalid_function_definition", `host function ${name}: ${msg}`);
  const slots = signatureSlots(sig);
  const arity = slots.length;
  let paramNames: string[] | null = null;
  if (spec.paramNames !== undefined) {
    const names = spec.paramNames;
    if (names.length !== arity) {
      throw invalid(`${names.length} parameter names for ${arity} parameters`);
    }
    for (let i = 0; i < names.length; i++) {
      const n = names[i]!;
      if (n === "") continue;
      if (names.slice(0, i).includes(n)) {
        throw invalid(`parameter name ${JSON.stringify(n)} used more than once`);
      }
    }
    paramNames = names.slice();
  }
  let variadic = false;
  let variadicAny = false;
  let varElem: HostSlot | null = null;
  if (spec.variadic === true) {
    if (arity === 0) throw invalid("a VARIADIC function needs a parameter");
    const last = slots[arity - 1]!;
    if (last.kind === "anyarray") {
      varElem = { kind: "anyelement", sig: NO_SIG, ctype: null, family: "" };
    } else if (last.kind === "anycompatiblearray") {
      varElem = { kind: "anycompatible", sig: NO_SIG, ctype: null, family: "" };
    } else if (last.kind === "any") {
      // VARIADIC "any": each spread argument is its own argument, of its own type.
      if (sig.rule !== null && sig.rule.kind === "sameAs" && sig.rule.arg === arity - 1) {
        throw invalid('same_as_input cannot name a VARIADIC "any" parameter');
      }
      varElem = { kind: "any", sig: NO_SIG, ctype: null, family: "" };
      variadicAny = true;
    } else if (last.kind === "exact" && last.ctype !== null && last.ctype.kind === "array") {
      const elem = last.ctype.elem;
      const s = sigOfResolved(elem);
      varElem =
        s !== null
          ? { kind: "exact", sig: s, ctype: null, family: "" }
          : { kind: "exact", sig: NO_SIG, ctype: elem, family: "" };
    } else {
      throw invalid("VARIADIC parameter must be an array");
    }
    variadic = true;
  }
  const given = spec.defaults ?? [];
  if (given.length > arity) {
    throw invalid(`${given.length} defaults for ${arity} parameters`);
  }
  const defaults: Value[] = [];
  const first = arity - given.length;
  for (let i = 0; i < given.length; i++) {
    const p = first + i;
    const sl = slots[p]!;
    if (slotPolymorphic(sl) || sl.kind === "family") {
      throw engineError(
        "feature_not_supported",
        `host function ${name}: a default for parameter ${p + 1} of type ${slotName(sl)} is not supported (a call decides its type)`,
      );
    }
    const c = checkValueOf(given[i]!, slotType(sl));
    if (c === null) {
      throw engineError(
        "datatype_mismatch",
        `host function ${name}: the default for parameter ${p + 1} is not a value of type ${slotName(sl)}`,
      );
    }
    defaults.push(c);
  }
  return { paramNames, defaults, variadic, varElem, variadicAny };
}

// slotType is the type a concrete (exact or container) slot names.
export function slotType(sl: HostSlot): ResolvedType {
  return sl.ctype ?? sigResolved(sl.sig);
}

// remapNotation is a call notation over a frozen registry's copies of its host types (freezeHosts):
// the variadic element slot re-pointed, and each default bound to the copy of its parameter's type (a
// host value names its type's entry). slots are the function's signature slots, re-pointed already.
export function remapNotation(
  n: CallNotation,
  slots: readonly HostSlot[],
  remap: Map<HostTypeEntry, HostTypeEntry>,
): CallNotation {
  if (n.defaults.length === 0 && n.varElem === null) return n;
  const first = slots.length - n.defaults.length;
  return {
    paramNames: n.paramNames,
    defaults: n.defaults.map((v, i) => checkValueOf(v, slotType(slots[first + i]!)) ?? v),
    variadic: n.variadic,
    varElem: n.varElem === null ? null : remapSlot(n.varElem, remap),
    variadicAny: n.variadicAny,
  };
}

// HostCallForm is one host function matched to a call's notation (PostgreSQL's expanded candidate):
// its slots in the call's argument order, how the call's arguments reach its parameters, and how many
// parameters take their defaults.
export type HostCallForm = {
  id: number;
  // argTypes is the concrete slot of each call argument (NO_SIG where the slot is generic, and
  // everywhere for a spread variadic form, which is never matched exactly).
  argTypes: readonly HostSig[];
  // gen is a generic function's entry with its slots and result rule in call order, null for a
  // concrete one.
  gen: HostFuncEntry | null;
  // params is the parameter of each call argument, null when the k-th argument is the k-th
  // parameter; nvargs counts the trailing arguments a spread variadic parameter collects (0: not
  // spread); ndargs counts the parameters left to their defaults.
  params: number[] | null;
  nvargs: number;
  ndargs: number;
  // ambiguous marks a form standing for two functions whose forms the call cannot tell apart
  // (PostgreSQL's oid-0 candidate): selecting it is 42725.
  ambiguous: boolean;
  // variadicKw marks a form taking the call's VARIADIC keyword: its last argument is the variadic
  // parameter's array (HostContext.variadic).
  variadicKw: boolean;
  // tier is the form's tier (D1, component_order.ts): its function's component's rank (a host
  // operator's own component's), FILE_TIER_RANK for a database's definition (funcdef.ts), or
  // RESERVED_TIER_RANK for a reserved function's.
  tier: number;
  // entry is a reserved function's registration (reserved_functions.ts functionForms), whose id
  // indexes the reserved tier's registrations rather than the host registry's; absent for a host
  // function.
  entry?: HostFuncEntry;
};

// formIdentity reports a form that passes the call's arguments to the parameters as written.
export function formIdentity(c: HostCallForm): boolean {
  return c.params === null && c.nvargs === 0 && c.ndargs === 0;
}

// operatorForms are the forms of host operators ops, their functions matched by position alone, each
// of its operator's tier (D1: the operator's own component, not its function's).
export function operatorForms(
  reg: HostFunctions,
  ops: readonly HostOperatorEntry[],
): HostCallForm[] {
  return ops.map((o) => {
    const fn = reg.functionAt(o.fn);
    return {
      id: o.fn,
      argTypes: fn.argTypes,
      gen: fn.generic() ? fn : null,
      params: null,
      nvargs: 0,
      ndargs: 0,
      ambiguous: false,
      variadicKw: false,
      tier: reg.operatorTier(o),
    };
  });
}

// formSigs reads a form's call-order argument types (the matchers' sigOf over forms).
export function formSigs(forms: readonly HostCallForm[]): (k: number) => readonly HostSig[] {
  return (k) => forms[k]!.argTypes;
}

// formGens reads a form's generic entry (the matchers' genOf over forms).
export function formGens(forms: readonly HostCallForm[]): (k: number) => HostFuncEntry | null {
  return (k) => forms[k]!.gen;
}

// formIndexes is 0 … forms.length-1, the candidate ids the matchers take over forms.
export function formIndexes(forms: readonly HostCallForm[]): number[] {
  return forms.map((_, k) => k);
}

// namedCall reports a call with a named argument.
export function namedCall(names: readonly (string | null)[]): boolean {
  return names.some((n) => n !== null);
}

// callForms lists the forms in which the host functions of name can take a call of nargs arguments
// (names[k] the k-th argument's name, null when positional, names itself null for a positional call;
// variadicKw the VARIADIC keyword on the last), in registration order — PostgreSQL's
// FuncnameGetCandidates. Positionally, a function takes its parameter count, fewer down to its
// defaults, or (variadic, without the keyword) its count or more, the trailing arguments spreading
// into its variadic parameter; with the keyword, only a variadic function of exactly that count,
// passed the array. In named notation a non-variadic function with parameter names takes the call
// when every name is one of its parameters not filled by a positional argument and every parameter
// left unfilled has a default. Two forms whose call-order slots are the same are one ambiguous form,
// except that a function taking the arguments as declared masks a variadic one's spread (PostgreSQL
// prefers the non-variadic). kind picks the functions of one kind (D10). null-safe.
export function callForms(
  reg: HostFunctions | null,
  name: string,
  nargs: number,
  names: readonly (string | null)[] | null,
  variadicKw: boolean,
  kind: FuncKind = "scalar",
): HostCallForm[] {
  const out: HostCallForm[] = [];
  if (reg === null) return out;
  const named = names !== null && namedCall(names);
  const fns = reg.entries();
  for (const id of reg.functionsNamed(name)) {
    const fn = fns[id]!;
    // The functions of the call's kind (D10): scalar for a value, set-returning for a FROM-clause
    // row source (host_srf.ts), window for a call with OVER (host_window.ts).
    if (fn.funcKind() !== kind) continue;
    const form = callForm(fn, id, nargs, names, named, variadicKw);
    if (form === null) continue;
    form.tier = reg.functionTier(id);
    addCallForm(out, form);
  }
  return out;
}

// callForm is callForms for one function: its form for the call, null when it cannot take it.
export function callForm(
  f: HostFuncEntry,
  id: number,
  nargs: number,
  names: readonly (string | null)[] | null,
  named: boolean,
  variadicKw: boolean,
): HostCallForm | null {
  const slots = signatureSlots(f);
  const arity = slots.length;
  const form: HostCallForm = {
    id,
    argTypes: f.argTypes,
    gen: null,
    params: null,
    nvargs: 0,
    ndargs: 0,
    ambiguous: false,
    variadicKw: false,
    tier: 0,
  };
  let eff: readonly HostSlot[];
  if (named) {
    if (f.variadic || f.paramNames === null || nargs > arity || nargs + f.defaults.length < arity) {
      return null;
    }
    const given = new Array<boolean>(arity).fill(false);
    const params = new Array<number>(nargs).fill(0);
    for (let k = 0; k < nargs; k++) {
      const n = names![k]!;
      if (n === null) {
        params[k] = k;
        given[k] = true;
        continue;
      }
      const p = f.paramNames.findIndex((pn) => pn !== "" && pn === n);
      if (p < 0 || given[p]) return null;
      params[k] = p;
      given[p] = true;
    }
    const firstDefault = arity - f.defaults.length;
    for (let p = 0; p < arity; p++) {
      if (given[p]) continue;
      if (p < firstDefault) return null;
      form.ndargs++;
    }
    form.params = params;
    eff = params.map((p) => slots[p]!);
  } else if (variadicKw) {
    if (!f.variadic || nargs !== arity) return null;
    form.variadicKw = true;
    eff = slots;
  } else if (f.variadic && nargs >= arity) {
    form.nvargs = nargs - arity + 1;
    const spread = slots.slice(0, arity - 1);
    for (let k = arity - 1; k < nargs; k++) spread.push(f.varElem!);
    eff = spread;
  } else if (nargs < arity && nargs + f.defaults.length >= arity) {
    form.ndargs = arity - nargs;
    eff = slots.slice(0, nargs);
  } else if (nargs === arity) {
    eff = slots;
  } else {
    return null;
  }
  if (!formIdentity(form)) {
    form.argTypes = eff.map((sl) =>
      sl.kind === "exact" && sl.ctype === null && form.nvargs === 0 ? sl.sig : NO_SIG,
    );
  }
  if (!f.generic()) return form;
  if (formIdentity(form)) {
    form.gen = f;
    return form;
  }
  form.gen = f.withSigs(f.argTypes, f.result, eff.slice(), callRule(form, f, eff.length));
  return form;
}

// callRule is a generic function's result rule over a form's call-order slots: same_as_input names
// the argument the parameter became, or, for a parameter the call omits, the parameter's declared
// type (a default's parameter is concrete), and for the spread variadic parameter its array slot.
function callRule(c: HostCallForm, f: HostFuncEntry, nargs: number): HostResultRule {
  const rule = f.rule!;
  if (rule.kind !== "sameAs") return rule;
  const p = rule.arg;
  const slots = f.slots!;
  const arity = slots.length;
  if (c.nvargs > 0 && p === arity - 1) {
    const sl = slots[p]!;
    if (slotPolymorphic(sl)) return { kind: "poly", poly: sl.kind };
    return { kind: "fixed", fixed: sl };
  }
  for (let k = 0; k < nargs; k++) {
    if (paramOf(c, k) === p) return { kind: "sameAs", arg: k };
  }
  return { kind: "fixed", fixed: slots[p]! };
}

// paramOf is the parameter call argument k reaches.
export function paramOf(c: HostCallForm, k: number): number {
  return c.params !== null ? c.params[k]! : k;
}

// formKeyOf spells a form's call-order slots, which two forms the call cannot tell apart share.
function formKeyOf(c: HostCallForm): string {
  let s = "";
  if (c.gen !== null) {
    for (const sl of c.gen.slots!) s += slotName(sl) + ",";
    return s;
  }
  for (const t of c.argTypes) s += sigName(t) + ",";
  return s;
}

// addCallForm appends form to forms, or, when an earlier form has the same call-order slots, keeps
// the one that passes the call as declared over a variadic spread, or else marks the earlier form
// ambiguous and drops form (PostgreSQL's FuncnameGetCandidates).
export function addCallForm(forms: HostCallForm[], form: HostCallForm): void {
  const key = formKeyOf(form);
  for (let k = 0; k < forms.length; k++) {
    if (formKeyOf(forms[k]!) !== key) continue;
    if (form.tier > forms[k]!.tier) {
      // a later component's form (a database's definition included) is masked by an earlier one's
      // it cannot be told apart from (builtin-registration.md D1, D12 item 4)
    } else if (form.tier < forms[k]!.tier) {
      forms[k] = form;
    } else if (form.nvargs > 0 && forms[k]!.nvargs === 0) {
      // the earlier non-variadic form masks the spread
    } else if (form.nvargs === 0 && forms[k]!.nvargs > 0) {
      forms[k] = form;
    } else {
      forms[k]!.ambiguous = true;
    }
    return;
  }
  forms.push(form);
}

// checkNamedCall rejects a named call's notation errors before any function is matched, as
// PostgreSQL's parser does: 42601 for a positional argument after a named one (a VARIADIC argument
// included) or a name used twice.
export function checkNamedCall(e: FuncCallArgs): void {
  const names = e.argNames;
  let seen = false;
  for (let k = 0; k < names.length; k++) {
    const n = names[k]!;
    if (n === null) {
      if (seen)
        throw engineError("syntax_error", "positional argument cannot follow named argument");
      continue;
    }
    seen = true;
    if (names.slice(0, k).includes(n)) {
      throw engineError("syntax_error", `argument name "${n}" used more than once`);
    }
  }
  if (seen && e.variadic && names.length > 0 && names[names.length - 1] === null) {
    throw engineError("syntax_error", "positional argument cannot follow named argument");
  }
}

// namedCallNoMatch is the 42883 of a named call no host function takes: jed's named-notation message
// for a name no function of the call's name has as a parameter (functions.md §11), else no overload.
export function namedCallNoMatch(reg: HostFunctions | null, e: FuncCallArgs): EngineError {
  const fns = reg === null ? [] : reg.entries();
  const ids = reg === null ? [] : reg.functionsNamed(e.name);
  for (const n of e.argNames) {
    if (n === null) continue;
    const found = ids.some((id) => (fns[id]!.paramNames ?? []).some((pn) => pn !== "" && pn === n));
    if (!found) {
      return engineError(
        "undefined_function",
        `function ${e.name} has no parameter named "${n}"`,
      ).hinted(FUNCTION_NO_MATCH);
    }
  }
  return noFuncOverload(e.name);
}

// finishHostCall builds the call node of the chosen form: the call's arguments (rargs, already
// converted for the form's slots) laid out in declared parameter order, an omitted parameter's
// default as a constant, and the spread variadic arguments collected into one array of their bound
// element type — or, for a VARIADIC "any" parameter, passed each as its own argument. call is a
// generic form's per-call types (call order), null for a concrete form. A form standing for two
// functions is 42725. The node is then completed (completeHostCall) over args, the call's arguments
// as written: its input collation and its prepare hook.
export function finishHostCall(
  scope: Scope,
  name: string,
  form: HostCallForm,
  rargs: RExpr[],
  call: GenericCall | null,
  op: boolean,
  params: ParamTypes | null,
  args: readonly Expr[],
): { node: RExpr; type: ResolvedType } {
  const r = buildHostCall(scope, name, form, rargs, call, op, params);
  if (form.variadicKw && r.node.kind === "hostFunc") {
    // The VARIADIC keyword passed the variadic parameter's array (HostContext.variadic).
    const shared = hostRegistryOf(scope)!.functionAt(form.id).staticInfo;
    const info = ownCallInfo(r.node.info ?? null, shared);
    info.variadic = true;
    r.node.info = info;
  }
  noteSetResult(scope, r.node);
  completeHostCall(scope, params, r.node, args);
  return r;
}

// buildHostCall is finishHostCall's node.
function buildHostCall(
  scope: Scope,
  name: string,
  form: HostCallForm,
  rargs: RExpr[],
  call: GenericCall | null,
  op: boolean,
  params: ParamTypes | null,
): { node: RExpr; type: ResolvedType } {
  const reg = hostRegistryOf(scope)!;
  if (form.ambiguous) throw ambiguousFuncOverload(name);
  const id = form.id;
  noteHostCall(params, reg, id);
  const fn = reg.functionAt(id);
  if (fn.variadicAny && form.variadicKw) {
    // VARIADIC "any" with the keyword: the last argument is passed as it is, and must be an array
    // (PostgreSQL's ParseFuncOrColumn), a bare NULL included.
    const last = call !== null && call.ctys.length > 0 ? call.ctys[call.ctys.length - 1]! : null;
    if (last === null || last.kind !== "array") {
      throw engineError("datatype_mismatch", "VARIADIC argument must be an array");
    }
  }
  if (formIdentity(form) || (fn.variadicAny && form.nvargs > 0)) {
    // The arguments are the parameters as declared, or a VARIADIC "any" spread, each its own
    // argument of its own type.
    if (fn.def !== null && !fn.variadicAny) {
      rargs = [...rargs];
      coerceDomainArgs(scope, fn, rargs, params);
    }
    if (call !== null) {
      const r = genericHostCallNode(reg, id, name, rargs, call.sigs, call.ctys, call.result);
      if (op && r.node.kind === "hostFunc") r.node.operator = reg.operatorOf(name, id);
      return r;
    }
    return hostCallNode(reg, id, name, rargs, op);
  }
  const arity = fn.argTypes.length;
  const out = new Array<RExpr | null>(arity).fill(null);
  const sigs: HostSig[] | null = call !== null ? new Array<HostSig>(arity).fill(NO_SIG) : null;
  const types: ResolvedType[] | null =
    call !== null ? new Array<ResolvedType>(arity).fill({ kind: "null" }) : null;
  let callSigs: readonly HostSig[] = call !== null ? call.sigs : form.argTypes;
  const fixed = form.nvargs > 0 ? arity - 1 : rargs.length;
  for (let k = 0; k < fixed; k++) {
    const p = paramOf(form, k);
    out[p] = rargs[k]!;
    if (sigs !== null) {
      sigs[p] = call!.sigs[k]!;
      types![p] = call!.ctys[k]!;
    }
  }
  if (form.nvargs > 0) {
    const node: RExpr & { kind: "array" } = {
      kind: "array",
      elements: rargs.slice(fixed),
      nested: false,
      coerceDecimal: false,
    };
    if (call !== null && call.sigs[fixed] !== NO_SIG) node.elemSig = call.sigs[fixed]!;
    out[arity - 1] = node;
    if (sigs !== null) {
      sigs[arity - 1] = NO_SIG;
      // The collected array: of the bound element type (every spread argument converted to it).
      const sl = fn.slots![arity - 1]!;
      if (sl.ctype !== null) {
        types![arity - 1] = sl.ctype;
      } else {
        try {
          types![arity - 1] = arrayOfType(call!.ctys[fixed]!);
        } catch {
          // an array element has no array type: the kernel reads the array's type as unknown
        }
      }
    }
  }
  coerceDomainArgs(scope, fn, out, params);
  const firstDefault = arity - fn.defaults.length;
  for (let p = 0; p < arity; p++) {
    if (out[p] !== null) continue;
    if (fn.defaultExprs !== null) {
      // A definition's DEFAULT expression, evaluated where the call omits the argument
      // (builtin-registration.md D12 item 2): so DEFAULT now() reads the statement's clock.
      out[p] = resolveFuncDefault(
        scope,
        fn,
        p,
        fn.defaultExprs[p - firstDefault]!,
        params ?? new ParamTypes(),
      );
    } else {
      out[p] = valueToRExpr(fn.defaults[p - firstDefault]!);
    }
    if (sigs !== null) {
      sigs[p] = fn.argTypes[p]!;
      types![p] = slotType(signatureSlots(fn)[p]!);
    }
  }
  const args = out as RExpr[];
  const r =
    call !== null
      ? genericHostCallNode(reg, id, name, args, sigs!, types!, call.result)
      : hostCallNode(reg, id, name, args, op);
  if (call === null) callSigs = form.argTypes;
  // The call's input collation is derived over its arguments as written (noteHostInputCollation).
  if (r.node.kind === "hostFunc") r.node.callSigs = callSigs;
  return r;
}
