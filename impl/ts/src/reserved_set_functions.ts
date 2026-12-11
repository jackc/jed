// The reserved component's set-returning functions resolved through the host signature matcher
// (builtin-registration.md §7 step 6c item 4). Every catalog.toml [[set_returning]] row a set kernel
// implements is registered once per process through registerFunction's validation as a SETOF or
// TABLE function naming its kernel (RESERVED_SET_FUNCTION_ROWS, reserved_functions.ts setFns); a
// FROM-clause call of one of those names is matched with the host set-returning functions of its
// name by the passes a scalar call's are (executor.ts resolveSetCall), the reserved registrations as
// the earliest tier (D1), and a chosen reserved registration binds its kernel's row source — the plan
// the engine's own producer runs, so its rows, cost, estimate and EXPLAIN are the built-in's. Mirrors
// impl/go/reserved_set_functions.go.

import type { KernelCall } from "./engine_kernel.ts";
import { FUNCTION_NO_MATCH } from "./error_hint.ts";
import { type EngineError, engineError } from "./errors.ts";
import {
  type AggCtx,
  type FuncCallArgs,
  noFuncOverload,
  type RegexFuncName,
  regexFuncNode,
  type RExpr,
  type ResolvedType,
  type SrfKind,
} from "./executor.ts";
import type { HostFuncEntry, HostFunctions } from "./extension.ts";
import { type HostCallForm, slotType } from "./host_call_form.ts";
import { reservedTierOf } from "./host_resolve.ts";
import { signatureSlots, slotPolymorphic } from "./host_signature.ts";
import type { Expr } from "./ast.ts";
import { type ReservedFuncs, setFns, settleReservedCall } from "./reserved_functions.ts";
import type { ReservedTier } from "./reserved_tier.ts";
import { type ParamTypes, rtCollatable, type Scope } from "./scope.ts";

// SetSource is a set kernel's row source over a call's settled arguments: the producer and the
// arguments it evaluates.
export interface SetSource {
  kind: SrfKind;
  args: RExpr[];
}

// SetKernelBinder builds a set kernel's row source over a call's settled arguments.
type SetKernelBinder = (c: KernelCall) => SetSource;

// rows binds a kernel whose producer reads the call's arguments as they are.
function rows(kind: SrfKind): SetKernelBinder {
  return (c) => ({ kind, args: c.args! });
}

// regex binds a regular-expression set kernel: one regexFunc node over the arguments (a constant
// pattern compiled once, regex.md §8c), whose matches or pieces the producer emits.
function regex(func: RegexFuncName, flagsIdx: number, kind: SrfKind): SetKernelBinder {
  return (c) => ({
    kind,
    args: [regexFuncNode(c.scope!, func, flagsIdx, c.args!, c.params!).node],
  });
}

// SET_KERNEL_BINDERS binds every set kernel of kernels.toml (set_returning = true) by name. A test
// checks the two agree.
export const SET_KERNEL_BINDERS: ReadonlyMap<string, SetKernelBinder> = new Map([
  ["regexp_matches", regex("matches", -1, "regexp_matches")],
  ["regexp_matches_flags", regex("matches", 2, "regexp_matches")],
  ["regexp_split_to_table", regex("split_to_table", -1, "regexp_split_to_table")],
  ["regexp_split_to_table_flags", regex("split_to_table", 2, "regexp_split_to_table")],
  ["jsonb_array_elements", rows("jsonb_array_elements")],
  ["jsonb_array_elements_text", rows("jsonb_array_elements_text")],
  ["json_array_elements", rows("json_array_elements")],
  ["json_array_elements_text", rows("json_array_elements_text")],
  ["jsonb_object_keys", rows("jsonb_object_keys")],
  ["json_object_keys", rows("json_object_keys")],
  ["jsonb_each", rows("jsonb_each")],
  ["jsonb_each_text", rows("jsonb_each_text")],
  ["json_each", rows("json_each")],
  ["json_each_text", rows("json_each_text")],
  ["jsonb_path_query", rows("jsonb_path_query")],
  ["jsonb_path_query_tz", rows("jsonb_path_query")],
]);

// hasSetRegistrations reports a name with reserved set-returning registrations in tier t.
export function hasSetRegistrations(t: ReservedTier, name: string): boolean {
  return setFns(t).named.has(name);
}

// SetCall is a FROM-clause call's match among the set-returning functions of its name: the chosen
// registration (its output, fn.set), the call's result type, and its row source — a reserved
// registration's built-in plan (srf), or a host function's node (host), which the "host" producer
// runs.
export interface SetCall {
  fn: HostFuncEntry;
  type: ResolvedType;
  host: RExpr | null;
  srf: SetSource | null;
}

// collatableParam reports a function with a parameter of a collatable type, whose call's result takes
// its input collation (collation.md §1): a concrete slot of one, or a family or polymorphic slot,
// which the call decides. A function with none returns its type's default collation, as
// PostgreSQL's does.
export function collatableParam(fn: HostFuncEntry): boolean {
  for (const sl of signatureSlots(fn)) {
    if (slotPolymorphic(sl) || sl.kind === "family" || rtCollatable(slotType(sl))) return true;
  }
  return false;
}

// namedSetCallNoMatch is the 42883 of a named set-returning call no registration takes:
// namedCallNoMatch's, a parameter name of the name's reserved registrations counting as a host
// function's does.
export function namedSetCallNoMatch(reg: HostFunctions | null, e: FuncCallArgs): EngineError {
  const fns = setFns(reservedTierOf(reg));
  const hostFns = reg === null ? [] : reg.entries();
  const hostIds = reg === null ? [] : reg.functionsNamed(e.name);
  const has = (f: HostFuncEntry, n: string): boolean =>
    (f.paramNames ?? []).some((pn) => pn !== "" && pn === n);
  for (const n of e.argNames) {
    if (n === null) continue;
    const found =
      (fns.named.get(e.name) ?? []).some((id) => has(fns.entries[id]!, n)) ||
      hostIds.some((id) => has(hostFns[id]!, n));
    if (!found) {
      return engineError(
        "undefined_function",
        `function ${e.name} has no parameter named "${n}"`,
      ).hinted(FUNCTION_NO_MATCH);
    }
  }
  return noFuncOverload(e.name);
}

// bindReservedSet binds a call of a reserved set-returning registration (form, of fns) to its set
// kernel's row source, its arguments adopted and laid out as bindReservedCall's are.
export function bindReservedSet(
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
): SetCall {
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
    false,
  );
  const srf = SET_KERNEL_BINDERS.get(s.call.k.name)!(s.call);
  return { fn: form.entry!, type: s.type, host: null, srf };
}
