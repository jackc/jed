// Engine kernels (spec/design/builtin-registration.md §2, §3.2 item 5, D2, D3; extensibility.md
// §4.2.5): code compiled into the core that a host registration names as its kernel instead of
// supplying a callback. The catalog — each kernel's name, contract and facts — is shared data
// (spec/functions/kernels.toml → kernels_gen.ts); binding a kernel to the built-in node kind and
// evaluation arm that runs it is this file's, by name. Mirrors impl/go/engine_kernel.go.
//
// A registration naming a kernel resolves to the built-in's own node ("arith" for int64_add,
// "casing" for text_lower, …), so it is evaluated, charged, folded, planned and estimated exactly as
// the built-in call is: it pays no callback path. What the registration adds rides on the node's
// `kreg`: its identity (a persisted expression's dependency, EXPLAIN's label) and a host result type
// (an integer kernel over a host type of its class). Its facts are the kernel's, so the built-in
// node's own facts are the registration's (builtin-registration.md D12).

import type { BinaryOp } from "./ast.ts";
import { EngineError, engineError } from "./errors.ts";
import {
  familyMatches,
  type RExpr,
  type ResolvedType,
  regexFuncNode,
  resolvedToScalar,
  type ScalarFuncName,
} from "./executor.ts";
import type { HostFunctionSpec, Volatility } from "./extension.ts";
import {
  type HostSig,
  type HostTypeEntry,
  hostIntValueOf,
  sigIsHost,
  sigName,
} from "./host_type.ts";
import {
  ENGINE_KERNEL_ROWS,
  type EngineKernelRow,
  type EngineKernelSlot as KernelSlotRow,
} from "./kernels_gen.ts";
import { widenFloatTo } from "./kernels.ts";
import type { LayoutClass } from "./layout_gen.ts";
import type { OperatorDesc } from "./operators.ts";
import type { ReservedTier } from "./reserved_tier.ts";
import { type ParamTypes, resolvedTypeOf, type Scope } from "./scope.ts";
import { promoteFloat, type ScalarType, scalarTypeFromName } from "./types.ts";
import type { Value } from "./value.ts";

export type { EngineKernelRow } from "./kernels_gen.ts";

// EngineKernelSlot is one slot of an engine kernel's contract, as engineKernels lists it: the types
// an argument or the result of a registration naming the kernel may have. A host type meets it when
// its layout class is one of `classes` (empty when the kernel relies on a value invariant no class
// guarantees); a built-in type when it is one of `types`, by canonical name ("i64", "text").
export interface EngineKernelSlot {
  classes: string[];
  types: string[];
}

// EngineKernelInfo describes one engine kernel, as engineKernels lists it: the name a host function
// names it by (HostFunctionSpec.engineKernel), its contract and its facts, which a function naming it
// takes as its defaults. `cost` is the units it charges to the statement's cost meter per call,
// before its arguments; `resultByteCost` the units per byte of a result it builds (0n when none).
export interface EngineKernelInfo {
  name: string;
  args: EngineKernelSlot[];
  result: EngineKernelSlot;
  volatility: Volatility;
  strict: boolean;
  traps: boolean;
  errors: string[];
  preservesEquality: boolean;
  // As an aggregate's transition function, the state the kernel returns retains the row's arguments
  // (charged to query memory per added row).
  keepsInputs: boolean;
  cost: bigint;
  resultByteCost: bigint;
}

// engineKernels returns every engine kernel a host function may name, in a fixed order: the kernels
// kernels.toml offers to a registration (host = true). The names, contracts and facts are jed's
// public API: a name, once listed, is renamed or retired only as a compatibility change. The result
// is a fresh copy.
export function engineKernels(): EngineKernelInfo[] {
  return ENGINE_KERNEL_ROWS.filter((k) => k.host).map((k) => ({
    name: k.name,
    args: k.args.map(slotInfo),
    result: slotInfo(k.result),
    volatility: k.volatility,
    strict: k.strict,
    traps: k.traps,
    errors: [...k.errors],
    preservesEquality: k.preservesEquality,
    keepsInputs: k.keepsInputs,
    cost: BigInt(k.cost),
    resultByteCost: BigInt(k.resultByteCost),
  }));
}

function slotInfo(s: KernelSlotRow): EngineKernelSlot {
  return { classes: [...s.classes], types: [...s.builtins] };
}

// describeSlot is the slot's contract for a message: "a type of class int64", "text".
export function describeSlot(s: KernelSlotRow): string {
  const parts = s.classes.map((c) => `a type of class ${c}`);
  if (s.classes.length === 0) parts.push(...s.builtins);
  return parts.join(" or ");
}

// slotAdmits reports whether signature type t meets the slot: a host type of one of its classes, or
// one of its built-in types.
export function slotAdmits(s: KernelSlotRow, t: HostSig): boolean {
  if (sigIsHost(t)) return s.classes.includes(t.cls);
  return s.builtins.includes(t);
}

// kernelNotOffered is the 0A000 for a registration (what) naming engine kernel k, which kernels.toml
// does not yet offer to a registration (host = false: a catalog row's kernel, bound only by its rows
// until they register through the public path, builtin-registration.md §7 step 6c item 1).
export function kernelNotOffered(k: EngineKernelRow, what: string): EngineError {
  return engineError(
    "feature_not_supported",
    `${what}: engine kernel ${k.name} is not offered to a registration`,
  );
}

// engineKernelNamed is the kernel catalog row named name, offered to a registration or not; null
// when there is none.
export function engineKernelNamed(name: string): EngineKernelRow | null {
  for (const k of ENGINE_KERNEL_ROWS) if (k.name === name) return k;
  return null;
}

// KernelCall is the call a kernel binder builds its node for.
export interface KernelCall {
  // k is the kernel bound.
  readonly k: EngineKernelRow;
  // args are the resolved arguments, tys their types (null for a registration's call, whose
  // arguments are already its slots' types).
  readonly args: RExpr[];
  readonly tys: readonly ResolvedType[] | null;
  // result is the call's result type: the integer scalar an integer kernel computes and range-checks
  // at (its class's carrier), a catalog row's result type, or null for a registration whose result
  // is a built-in type the kernel fixes itself.
  readonly result: ScalarType | null;
  // scope and params are the statement's resolution context, for a kernel whose node is built at
  // resolve (a regular expression compiled once); null off a catalog row's call.
  readonly scope: Scope | null;
  readonly params: ParamTypes | null;
}

// A KernelBinder builds the built-in node that runs a kernel over a call's resolved arguments. Only a
// kernel no registration may name (kernels.toml host = false) may throw.
export type KernelBinder = (c: KernelCall) => RExpr;

// sfKernel binds a kernel evaluated by a "scalarFunc" arm: func over the arguments, at result when
// the kernel fixes its result type, else at the call's. Over a catalog row's arguments every float
// function computes at its first operand's float width (argWidth) — pow promotes a float pair to its
// common width — and a kernel computing at f64 takes an f32 argument through the implicit f32 → f64
// cast (float.md §2, cost.md "Mixed-width floats"); abs keeps its operand's width. The integer
// to_char takes its operand's width too (formatting.md §6).
function sfKernel(func: ScalarFuncName, fixed: ScalarType | null): KernelBinder {
  return (c) => {
    const result = fixed ?? c.result!;
    const args = c.args;
    const tys = c.tys;
    let argWidth: ScalarType | undefined;
    if (tys !== null) {
      const t0 = tys[0];
      if (func === "pow" && t0!.kind === "float" && tys[1]!.kind === "float") {
        argWidth = promoteFloat(t0!.ty, tys[1]!.ty);
        args[0] = widenFloatTo(args[0]!, t0!.ty, argWidth);
        args[1] = widenFloatTo(args[1]!, tys[1]!.ty, argWidth);
      } else if (t0 !== undefined && t0.kind === "float") {
        argWidth = t0.ty;
      } else if (func === "to_char" && t0!.kind === "int") {
        argWidth = t0!.ty;
      }
      // (A mixed-width pow pair was already widened to f64 above.)
      const powWidened = func === "pow" && argWidth === "f64";
      if (c.k.name !== "float_abs" && result === "f64" && !powWidened) {
        for (let i = 0; i < args.length; i++) {
          const t = tys[i]!;
          if (t.kind === "float" && t.ty === "f32") args[i] = widenFloatTo(args[i]!, "f32", "f64");
        }
        if (argWidth === "f32") argWidth = "f64";
      }
    }
    const vol = c.k.volatility;
    return {
      kind: "scalarFunc",
      func,
      args,
      result,
      argWidth,
      immutableCall: vol === "immutable",
      volatileCall: vol === "volatile",
    };
  };
}

// ROW_SCALAR_KERNELS are the kernels of the catalog's scalar function rows each evaluated by one
// "scalarFunc" arm (kernels.toml's row kernels, builtin-registration.md §7 step 6c item 1 (a)), with
// the arm each runs. Mirrors impl/go/engine_kernel.go rowScalarKernels.
const ROW_SCALAR_KERNELS: readonly (readonly [string, ScalarFuncName])[] = [
  // decimal
  ["decimal_abs", "abs"],
  ["decimal_round", "round"],
  ["decimal_round_to", "round"],
  ["decimal_ceil", "ceil"],
  ["decimal_floor", "floor"],
  ["decimal_trunc", "trunc"],
  ["decimal_trunc_to", "trunc"],
  ["decimal_sqrt", "sqrt"],
  ["decimal_exp", "exp"],
  ["decimal_ln", "ln"],
  ["decimal_log", "log"],
  ["decimal_log10", "log10"],
  ["decimal_log_base", "log"],
  ["decimal_power", "pow"],
  ["decimal_sign", "sign"],
  ["decimal_scale", "scale"],
  ["decimal_min_scale", "min_scale"],
  ["decimal_trim_scale", "trim_scale"],
  ["integer_factorial", "factorial"],
  // float
  ["float_abs", "abs"],
  ["float_ceil", "ceil"],
  ["float_floor", "floor"],
  ["float_trunc", "trunc"],
  ["float_round", "round"],
  ["float_round_to", "round"],
  ["float_sqrt", "sqrt"],
  ["float_exp", "exp"],
  ["float_ln", "ln"],
  ["float_log10", "log10"],
  ["float_sin", "sin"],
  ["float_cos", "cos"],
  ["float_tan", "tan"],
  ["float_cbrt", "cbrt"],
  ["float_radians", "radians"],
  ["float_degrees", "degrees"],
  ["float_asin", "asin"],
  ["float_acos", "acos"],
  ["float_atan", "atan"],
  ["float_cot", "cot"],
  ["float_sinh", "sinh"],
  ["float_cosh", "cosh"],
  ["float_tanh", "tanh"],
  ["float_asinh", "asinh"],
  ["float_acosh", "acosh"],
  ["float_atanh", "atanh"],
  ["float_sign", "sign"],
  ["float_power", "pow"],
  ["float_atan2", "atan2"],
  ["float_pi", "pi"],
  // datetime
  ["interval_justify_hours", "justify_hours"],
  ["interval_justify_days", "justify_days"],
  ["interval_justify", "justify_interval"],
  ["timestamp_age", "age"],
  ["timestamptz_age", "age"],
  ["timestamp_age_today", "age"],
  ["timestamptz_age_today", "age"],
  ["date_current", "current_date"],
  ["time_local", "localtime"],
  ["timestamp_local", "localtimestamp"],
  ["timestamptz_now", "now"],
  ["timestamptz_clock", "clock_timestamp"],
  ["date_part", "date_part"],
  ["timestamp_part", "date_part"],
  ["timestamptz_part", "date_part"],
  ["interval_part", "date_part"],
  ["time_part", "date_part"],
  // The to_char kernels share one arm, which reads the operand's type (and an integer's width).
  ["timestamp_to_char", "to_char"],
  ["timestamptz_to_char", "to_char"],
  ["interval_to_char", "to_char"],
  ["int32_to_char", "to_char"],
  ["int64_to_char", "to_char"],
  ["decimal_to_char", "to_char"],
  ["float32_to_char", "to_char"],
  ["float64_to_char", "to_char"],
  ["text_to_timestamp", "to_timestamp"],
  ["text_to_date", "to_date"],
  ["text_to_number", "to_number"],
  ["float_to_timestamp", "to_timestamp"],
  // uuid
  ["uuid_extract_version", "uuid_extract_version"],
  ["uuid_extract_timestamp", "uuid_extract_timestamp"],
  ["uuid_v4", "uuidv4"],
  ["uuid_v7", "uuidv7"],
  ["uuid_v7_shifted", "uuidv7"],
  // sequences and session
  ["sequence_nextval", "nextval"],
  ["sequence_currval", "currval"],
  ["sequence_setval", "setval"],
  ["sequence_setval_called", "setval"],
  ["sequence_lastval", "lastval"],
  ["session_current_setting", "current_setting"],
  ["session_current_setting_missing_ok", "current_setting"],
  // text, bpchar and bytea
  ["bytea_length", "length"],
  ["bpchar_length", "length"],
  ["text_octet_length", "octet_length"],
  ["bytea_octet_length", "octet_length"],
  ["bpchar_octet_length", "octet_length"],
  ["text_bit_length", "bit_length"],
  ["bytea_bit_length", "bit_length"],
  ["text_substr_from", "substr"],
  ["bytea_substr_from", "substr"],
  ["bytea_substr", "substr"],
  ["text_overlay", "overlay"],
  ["text_overlay_for", "overlay"],
  ["bytea_overlay", "overlay"],
  ["bytea_overlay_for", "overlay"],
  ["text_left", "left"],
  ["text_right", "right"],
  ["text_lpad", "lpad"],
  ["text_lpad_fill", "lpad"],
  ["text_rpad", "rpad"],
  ["text_rpad_fill", "rpad"],
  ["text_btrim_chars", "btrim"],
  ["text_ltrim_chars", "ltrim"],
  ["text_rtrim_chars", "rtrim"],
  ["bytea_btrim", "btrim"],
  ["bytea_ltrim", "ltrim"],
  ["bytea_rtrim", "rtrim"],
  ["text_replace", "replace"],
  ["text_translate", "translate"],
  ["text_repeat", "repeat"],
  ["text_reverse", "reverse"],
  ["text_strpos", "strpos"],
  ["bytea_position", "strpos"],
  ["text_split_part", "split_part"],
  ["text_starts_with", "starts_with"],
  ["text_ascii", "ascii"],
  ["integer_chr", "chr"],
  ["text_initcap", "initcap"],
  ["integer_to_hex", "to_hex"],
  ["bytea_encode", "encode"],
  ["text_decode", "decode"],
  ["bytea_get_byte", "get_byte"],
  ["bytea_set_byte", "set_byte"],
  ["bytea_get_bit", "get_bit"],
  ["bytea_set_bit", "set_bit"],
  ["text_md5", "md5"],
  ["bytea_md5", "md5"],
  ["bytea_sha224", "sha224"],
  ["bytea_sha256", "sha256"],
  ["bytea_sha384", "sha384"],
  ["bytea_sha512", "sha512"],
  ["text_quote_literal", "quote_literal"],
  ["text_quote_ident", "quote_ident"],
  ["text_quote_nullable", "quote_nullable"],
  ["text_like_escape", "like_escape"],
  ["text_similar_escape", "similar_to_escape"],
  ["text_similar_escape_with", "similar_to_escape"],
  // json
  ["jsonb_typeof", "jsonb_typeof"],
  ["json_typeof", "json_typeof"],
  ["jsonb_array_length", "jsonb_array_length"],
  ["json_array_length", "json_array_length"],
  ["jsonb_strip_nulls", "jsonb_strip_nulls"],
  ["json_strip_nulls", "json_strip_nulls"],
  ["jsonb_pretty", "jsonb_pretty"],
  ["json_serialize", "json_serialize"],
  ["jsonb_serialize", "json_serialize"],
];

// ENGINE_KERNEL_BINDERS binds every kernel of kernels.toml by name. A test checks the two agree.
export const ENGINE_KERNEL_BINDERS: ReadonlyMap<string, KernelBinder> = (() => {
  const arith =
    (op: BinaryOp): KernelBinder =>
    (c) => ({ kind: "arith", op, result: c.result!, lhs: c.args[0]!, rhs: c.args[1]! });
  const casing =
    (upper: boolean): KernelBinder =>
    (c) => ({ kind: "casing", upper, arg: c.args[0]! });
  // regex binds a regular-expression substring kernel to its "regexFunc" node, which owns the
  // pattern's precompilation and the regex cost units (regex.md §8e, §8f.3).
  const regex =
    (func: "substring" | "similar_substring"): KernelBinder =>
    (c) =>
      regexFuncNode(c.scope!, func, -1, c.args, c.params!).node;
  const m = new Map<string, KernelBinder>([
    ["text_lower", casing(false)],
    ["text_upper", casing(true)],
    ["text_length", sfKernel("length", "i32")],
    ["text_concat", sfKernel("text_concat", "text")],
    ["text_btrim", sfKernel("btrim", "text")],
    ["text_ltrim", sfKernel("ltrim", "text")],
    ["text_rtrim", sfKernel("rtrim", "text")],
    ["text_substr", sfKernel("substr", "text")],
    ["text_substring_regex", regex("substring")],
    ["text_substring_similar", regex("similar_substring")],
  ]);
  for (const [name, func] of ROW_SCALAR_KERNELS) m.set(name, sfKernel(func, null));
  for (const cls of ["int16", "int32", "int64"]) {
    m.set(`${cls}_add`, arith("add"));
    m.set(`${cls}_sub`, arith("sub"));
    m.set(`${cls}_mul`, arith("mul"));
    m.set(`${cls}_div`, arith("div"));
    m.set(`${cls}_mod`, arith("mod"));
    m.set(`${cls}_neg`, (c) => ({ kind: "neg", result: c.result!, operand: c.args[0]! }));
    m.set(`${cls}_abs`, sfKernel("abs", null));
    for (const to of ["int16", "int32", "int64"]) {
      if (to === cls) continue;
      // An integer conversion: a cast node at the target class's carrier, whose kernel binding makes
      // it a lane-value conversion (evalKernelIntConvert).
      m.set(`${cls}_to_${to}`, (c) => ({
        kind: "cast",
        target: c.result!,
        typmod: null,
        varcharLen: null,
        temporal: null,
        operand: c.args[0]!,
      }));
    }
  }
  return m;
})();

// RowKernel is an engine kernel implementing a catalog row (kernels.toml builtin,
// builtin-registration.md §7 step 6c item 1): at the argument types `types`, or at every type tuple
// of the row when `types` is null (a whole-row entry, by families).
export interface RowKernel {
  readonly kernel: EngineKernelRow;
  readonly bind: KernelBinder;
  readonly types: readonly ScalarType[] | null;
}

// attachRowKernels attaches each kernel's builtin entries to the rows of tier t they name, once per
// tier (ReservedTier.rowKernels): an entry by families to the row with exactly those argument
// families, one by types to the row of its name and arity whose families admit them (verify.rb check
// 28 holds that there is exactly one). It runs on the first row-kernel lookup rather than while the
// tier is built, because reserved_tier.ts imports nothing at runtime but generated rows (its module
// initializers build the tier before the binders' modules have run).
function attachRowKernels(t: ReservedTier): Map<OperatorDesc, RowKernel[]> {
  const out = new Map<OperatorDesc, RowKernel[]>();
  const attach = (o: OperatorDesc, rk: RowKernel): void => {
    const list = out.get(o);
    if (list === undefined) out.set(o, [rk]);
    else list.push(rk);
  };
  for (const k of ENGINE_KERNEL_ROWS) {
    const bind = ENGINE_KERNEL_BINDERS.get(k.name)!;
    for (const b of k.builtin) {
      for (const o of t.namedRows(b.name)) {
        if (o.argFamilies.length !== b.types.length) continue;
        if (b.families) {
          if (o.argFamilies.every((f, j) => f === b.types[j]))
            attach(o, { kernel: k, bind, types: null });
          continue;
        }
        const types: ScalarType[] = [];
        let match = true;
        for (let j = 0; j < b.types.length; j++) {
          const st = scalarTypeFromName(b.types[j]!);
          if (st === undefined) {
            throw new Error(`BUG: kernels.toml ${k.name} names unknown type ${b.types[j]}`);
          }
          types.push(st);
          match &&= familyMatches(o.argFamilies[j]!, resolvedTypeOf(st));
        }
        if (match) attach(o, { kernel: k, bind, types });
      }
    }
  }
  t.rowKernels = out;
  return out;
}

const NO_ROW_KERNELS: readonly RowKernel[] = [];

// rowKernelAt is the kernel implementing row o of tier t at argument types tys; null when none does
// (a row a resolver hook types).
export function rowKernelAt(
  t: ReservedTier,
  o: OperatorDesc,
  tys: readonly ResolvedType[],
): RowKernel | null {
  const kernels = (t.rowKernels ?? attachRowKernels(t)).get(o) ?? NO_ROW_KERNELS;
  for (const rk of kernels) {
    const types = rk.types;
    if (types === null) return rk;
    let match = types.length === tys.length;
    for (let j = 0; match && j < tys.length; j++) match = resolvedToScalar(tys[j]!) === types[j];
    if (match) return rk;
  }
  return null;
}

// KernelBinding is what a host registration naming an engine kernel adds to the built-in node it
// binds to (the node's `kreg`).
export interface KernelBinding {
  // The host function's id in the frozen registry: a persisted expression records it as a
  // dependency, and the index, CHECK and generation-expression rules read its declarations.
  readonly fn: number;
  // The call's spelling — the function name, or an operator's symbol when op — which EXPLAIN renders
  // as it renders a callback's call.
  readonly label: string;
  readonly op: boolean;
  // The declared result type when it is a host type: the node computes at the class's carrier and
  // binds the value to it, with the type's own out-of-range error.
  readonly hostResult: HostTypeEntry | null;
  // def marks the call of a database's function definition (funcdef.ts): its persisted uses name
  // the definition and record no host dependency.
  readonly def?: boolean;
  // castKernel marks the node of a cast computed directly by a kernel (HostCastSpec.engineKernel),
  // which records no dependency.
  readonly castKernel?: boolean;
}

// kregOf is a node's kernel binding, or undefined for every node a built-in call or a callback's
// call produced.
export function kregOf(e: RExpr): KernelBinding | undefined {
  return (e as { kreg?: KernelBinding }).kreg;
}

// kregEqual reports whether two nodes' kernel bindings are the same registration (or both absent),
// so an index expression over one host function's kernel call never matches another's.
export function kregEqual(a: KernelBinding | undefined, b: KernelBinding | undefined): boolean {
  if (a === undefined || b === undefined) return a === b;
  return a.fn === b.fn;
}

// classCarrier is the built-in integer scalar an integer layout class computes at.
export function classCarrier(cls: LayoutClass): ScalarType | null {
  switch (cls) {
    case "int16":
      return "i16";
    case "int32":
      return "i32";
    case "int64":
      return "i64";
    default:
      return null;
  }
}

// kernelHostInt is an integer kernel's computed result n bound to the host result type of k.
export function kernelHostInt(k: KernelBinding, n: bigint): Value {
  return hostIntValueOf(k.hostResult!, n);
}

// kernelRangeError maps an integer kernel's error over a host result type: the carrier's
// out-of-range (22003) becomes the type's own, as the type's class check reports it
// (host-types.md §2.1); every other error passes through.
export function kernelRangeError(k: KernelBinding, err: unknown): unknown {
  if (err instanceof EngineError && err.state === "numeric_value_out_of_range") {
    return k.hostResult!.outOfRange();
  }
  return err;
}

// kernelArgs is a kernel-bound node's arguments in call order: an operator node's operands, a unary
// node's (or an integer conversion's cast node's) operand, a function node's arguments.
export function kernelArgs(e: RExpr): RExpr[] {
  switch (e.kind) {
    case "arith":
      return [e.lhs, e.rhs];
    case "neg":
    case "cast":
      return [e.operand];
    case "casing":
      return [e.arg];
    case "scalarFunc":
      return e.args;
    default:
      return [];
  }
}

// The facts a registration naming an engine kernel resolves to: always the kernel's.
export interface EngineKernelFacts {
  readonly kernel: EngineKernelRow;
  readonly volatility: Volatility;
  readonly traps: boolean;
  readonly preservesEquality: boolean;
  readonly strict: boolean;
  readonly keepsInputs: boolean;
}

// resolveEngineKernel checks host function spec, which names an engine kernel, against the kernel's
// contract and facts (builtin-registration.md D2, D3, D12) and returns the facts its entry takes: an
// unknown kernel is 42883; one kernels.toml does not offer to a registration (host = false) is 0A000;
// an arity, argument or result type the contract does not admit, a fact declared other than the
// kernel's (weaker or stronger), or a declared cost is 22023. A fact left undeclared is the kernel's,
// so the registration's facts are always exactly the kernel's. argTypes and result are the spec's
// resolved types.
export function resolveEngineKernel(
  spec: HostFunctionSpec,
  argTypes: readonly HostSig[],
  result: HostSig,
): EngineKernelFacts {
  const name = spec.name;
  const kname = spec.engineKernel!;
  const k = engineKernelNamed(kname);
  if (k === null) {
    throw engineError(
      "undefined_function",
      `host function ${name}: engine kernel ${JSON.stringify(kname)} does not exist`,
    );
  }
  if (!k.host) throw kernelNotOffered(k, `host function ${name}`);
  const fail = (msg: string): EngineError =>
    engineError("invalid_parameter_value", `host function ${name}: engine kernel ${k.name} ${msg}`);
  if (argTypes.length !== k.args.length) {
    throw fail(`takes ${k.args.length} arguments, not ${argTypes.length}`);
  }
  for (let i = 0; i < argTypes.length; i++) {
    const t = argTypes[i]!;
    if (!slotAdmits(k.args[i]!, t)) {
      throw fail(
        `does not accept ${sigName(t)} as argument ${i + 1} (it takes ${describeSlot(k.args[i]!)})`,
      );
    }
  }
  if (!slotAdmits(k.result, result)) {
    throw fail(`does not return ${sigName(result)} (it returns ${describeSlot(k.result)})`);
  }
  if (spec.cost !== undefined || spec.sizeCost !== undefined) {
    throw fail("charges its own cost; a function naming it declares none");
  }
  const mismatch = (fact: string, kernel: string, declared: string): EngineError =>
    fail(`has ${fact} = ${kernel}; the registration declares ${fact} = ${declared}`);
  if (spec.volatility !== undefined && spec.volatility !== k.volatility) {
    throw mismatch("volatility", k.volatility, spec.volatility);
  }
  if (spec.traps !== undefined && spec.traps !== k.traps) {
    throw mismatch("traps", String(k.traps), String(spec.traps));
  }
  if (spec.preservesEquality !== undefined && spec.preservesEquality !== k.preservesEquality) {
    throw mismatch(
      "preserves_equality",
      String(k.preservesEquality),
      String(spec.preservesEquality),
    );
  }
  if (spec.strict !== undefined && spec.strict !== k.strict) {
    throw mismatch("strict", String(k.strict), String(spec.strict));
  }
  if (spec.keepsInputs !== undefined && spec.keepsInputs !== k.keepsInputs) {
    throw mismatch("keeps_inputs", String(k.keepsInputs), String(spec.keepsInputs));
  }
  return {
    kernel: k,
    volatility: k.volatility,
    traps: k.traps,
    preservesEquality: k.preservesEquality,
    strict: k.strict,
    keepsInputs: k.keepsInputs,
  };
}
