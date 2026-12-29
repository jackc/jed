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
  type AggPlan,
  type ArrayFuncName,
  type EnumFunc,
  slotMatches,
  type RangeFuncName,
  type RangeOpName,
  type RangeSetOpName,
  type RegexFuncName,
  type RExpr,
  type ResolvedType,
  regexFuncNode,
  type JsonAggFlags,
  type JsonPathFnKind,
  type ScalarFuncName,
  type VariadicFuncName,
  type WindowPlan,
} from "./executor.ts";
import type { EnumType } from "./enum_type.ts";
import type { PathSetMode } from "./json.ts";
import { rangeByName, type RangeElem, rangeElemOf } from "./range.ts";
import type { HostFunctionSpec, Volatility } from "./extension.ts";
import {
  builtinSigNamed,
  type HostSig,
  type HostTypeEntry,
  intEntryValue,
  sigEqual,
  sigIsRegistered,
  sigName,
} from "./host_type.ts";
import { sigOfResolved, sigResolved } from "./host_resolve.ts";
import {
  ENGINE_KERNEL_ROWS,
  type EngineKernelColumn,
  type EngineKernelRow,
  type EngineKernelSlot as KernelSlotRow,
} from "./kernels_gen.ts";
import {
  familyMembers,
  type GenericSignature,
  type HostSlot,
  signatureSlots,
  slotPolymorphic,
} from "./host_signature.ts";
import { widenFloatTo } from "./kernels.ts";
import type { LayoutClass } from "./layout_gen.ts";
import type { AggregateDesc, OperatorDesc, WindowDesc } from "./operators.ts";
import type { ReservedTier } from "./reserved_tier.ts";
import { regexMatchNode } from "./resolve.ts";
import { type ParamTypes, rtName, type Scope } from "./scope.ts";
import { promoteFloat, type ScalarType } from "./types.ts";
import type { Value } from "./value.ts";

export type { EngineKernelRow } from "./kernels_gen.ts";

// EngineKernelSlot is one slot of an engine kernel's contract, as engineKernels lists it: the types
// an argument or the result of a registration naming the kernel may have. A host type meets it when
// its layout class is one of `classes` (empty when the kernel relies on a value invariant no class
// guarantees); a built-in type when it is one of `types`, by canonical name ("i64", "text").
export interface EngineKernelSlot {
  classes: string[];
  types: string[];
  // polymorphic is the pseudo-type the slot names ("anyelement", "any"), "" for none: a
  // registration's slot meets it by naming the same pseudo-type, and the call binds it (an aggregate
  // kernel's, such as any_min's).
  polymorphic: string;
}

// EngineKernelInfo describes one engine kernel, as engineKernels lists it: the name a host function
// names it by (HostFunctionSpec.engineKernel), its contract and its facts, which a function naming it
// takes as its defaults. `cost` is the units it charges to the statement's cost meter per call,
// before its arguments (an aggregate kernel's per row it folds); `resultByteCost` the units per byte
// of a result it builds (0n when none). `aggregate` reports an aggregate kernel: the whole aggregate,
// named by a host aggregate (HostAggregateSpec.engineKernel) rather than by a function.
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
  aggregate: boolean;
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
    aggregate: k.aggregate === true,
  }));
}

function slotInfo(s: KernelSlotRow): EngineKernelSlot {
  return { classes: [...s.classes], types: [...s.builtins], polymorphic: s.polymorphic ?? "" };
}

// describeSlot is the slot's contract for a message: "a type of class int64", "text".
export function describeSlot(s: KernelSlotRow): string {
  const parts = s.classes.map((c) => `a type of class ${c}`);
  if (s.classes.length === 0) parts.push(...s.builtins);
  if (s.polymorphic !== undefined) parts.push(s.polymorphic);
  return parts.join(" or ");
}

// slotAdmits reports whether signature type t meets the slot: a host type of one of its classes, or
// one of its built-in types. A polymorphic slot admits no signature type (its kernel is not offered).
export function slotAdmits(s: KernelSlotRow, t: HostSig): boolean {
  if (s.polymorphic !== undefined) return false;
  if (sigIsRegistered(t)) return s.classes.includes(t.cls);
  return s.builtins.includes(sigName(t));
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
  // arguments are already its slots' types, and for an operator row's call). args is null for an
  // operator row's call, whose operands are lhs and rhs (rhs null for a unary row), so binding an
  // operator allocates no argument list (callArg reads either).
  readonly args: RExpr[] | null;
  readonly tys: readonly ResolvedType[] | null;
  readonly lhs: RExpr | null;
  readonly rhs: RExpr | null;
  // elem is a range operator's element type, which its node carries ("rangeOp" elem); null off one.
  readonly elem: RangeElem | null;
  // result is the call's result type: the integer scalar an integer kernel computes and range-checks
  // at (its class's carrier), a catalog row's result type, or null for a registration whose result
  // is a built-in type the kernel fixes itself.
  readonly result: ScalarType | null;
  // scope and params are the statement's resolution context, for a kernel whose node is built at
  // resolve (a regular expression compiled once); null off a catalog row's call.
  readonly scope: Scope | null;
  readonly params: ParamTypes | null;
  // variadic reports a call passing its VARIADIC parameter's array with the VARIADIC keyword; absent
  // (false) off a registration's call.
  readonly variadic?: boolean;
}

// A KernelBinder builds the built-in node that runs a kernel over a call's resolved arguments. Only a
// kernel no registration may name (kernels.toml host = false) may throw.
export type KernelBinder = (c: KernelCall) => RExpr;

// callArg is the call's argument i: args[i], or an operator row's operand.
function callArg(c: KernelCall, i: number): RExpr {
  if (c.args !== null) return c.args[i]!;
  return i === 0 ? c.lhs! : c.rhs!;
}

// callArgList is the call's arguments as a list: args, or a fresh list of an operator row's
// operands.
function callArgList(c: KernelCall): RExpr[] {
  if (c.args !== null) return c.args;
  return c.k.args.length === 1 ? [c.lhs!] : [c.lhs!, c.rhs!];
}

// sfKernel binds a kernel evaluated by a "scalarFunc" arm: func over the arguments, at result when
// the kernel fixes its result type, else at the call's. Over a catalog row's arguments every float
// function computes at its first operand's float width (argWidth) — pow promotes a float pair to its
// common width — and a kernel computing at f64 takes an f32 argument through the implicit f32 → f64
// cast (float.md §2, cost.md "Mixed-width floats"); abs keeps its operand's width. The integer
// to_char takes its operand's width too (formatting.md §6).
function sfKernel(func: ScalarFuncName, fixed: ScalarType | null): KernelBinder {
  return (c) => {
    // A result with no scalar member (bytea's, uuid's: builtin-registration.md §3.6 item 5) leaves
    // the node's result null.
    const result = fixed ?? c.result;
    const args = callArgList(c);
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
  // div (builtin-registration.md §7 step 6c item 4): an integer argument converts inside the arm.
  ["decimal_div_trunc", "div"],
  // make_date / make_time / make_timestamp (§7 step 6c item 4).
  ["make_date", "make_date"],
  ["make_time", "make_time"],
  ["make_timestamp", "make_timestamp"],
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
  // sequences
  ["sequence_nextval", "nextval"],
  ["sequence_currval", "currval"],
  ["sequence_setval", "setval"],
  ["sequence_setval_called", "setval"],
  ["sequence_lastval", "lastval"],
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
    (c) => ({ kind: "arith", op, result: c.result!, lhs: callArg(c, 0), rhs: callArg(c, 1) });
  const neg: KernelBinder = (c) => ({ kind: "neg", result: c.result!, operand: callArg(c, 0) });
  const casing =
    (upper: boolean): KernelBinder =>
    (c) => ({ kind: "casing", upper, arg: callArg(c, 0) });
  // regex binds a regular-expression substring kernel to its "regexFunc" node, which owns the
  // pattern's precompilation and the regex cost units (regex.md §8e, §8f.3).
  const regex =
    (func: "substring" | "similar_substring"): KernelBinder =>
    (c) =>
      regexFuncNode(c.scope!, func, -1, c.args!, c.params!).node;
  // regexFn binds a regexp_* function kernel to its "regexFunc" node, the flags at argument flagsIdx
  // (-1 for none): a constant pattern compiles once (regex.md §5).
  const regexFn =
    (func: RegexFuncName, flagsIdx: number): KernelBinder =>
    (c) =>
      regexFuncNode(c.scope!, func, flagsIdx, c.args!, c.params!).node;
  // variadicFn binds a VARIADIC "any" function kernel to its "variadic" node: the fixed arguments and
  // then each spread argument, or the array the VARIADIC keyword passed (array-functions.md §12;
  // builtin-registration.md §7 step 6c item 4).
  const variadicFn =
    (func: VariadicFuncName): KernelBinder =>
    (c) => ({
      kind: "variadic",
      func,
      args: c.args!,
      arrayForm: c.variadic === true,
      immutableCall: c.k.volatility === "immutable",
    });
  // jsonSet binds jsonb_set / jsonb_set_lax / jsonb_insert to the "jsonSetInsert" node over the
  // declared parameters, the defaults filled (json-sql-functions.md §2).
  const jsonSet =
    (mode: PathSetMode, lax: boolean): KernelBinder =>
    (c) => ({ kind: "jsonSetInsert", mode, lax, args: c.args! });
  const jsonObject =
    (json: boolean): KernelBinder =>
    (c) => ({ kind: "jsonObjectFromArrays", json, args: c.args! });
  // jsonpathFn binds a scalar jsonpath query function to its "jsonPathFn" node (jsonpath.md §5):
  // target, path, vars and silent, a _tz form PostgreSQL's stable twin.
  const jsonpathFn =
    (pathFnKind: JsonPathFnKind, tz: boolean): KernelBinder =>
    (c) => ({ kind: "jsonPathFn", pathFnKind, tz, args: c.args! });
  // rangeCtor binds a range constructor (range-functions.md §2) to the "rangeCtor" node over its
  // range type's element: the kernel coerces each bound assignment-style and parses the flags. The
  // element is read on the first bind (this table is built while the module graph initializes).
  const rangeCtor = (id: string): KernelBinder => {
    let elem: RangeElem | null = null;
    return (c) => {
      if (elem === null) {
        const desc = rangeByName(id);
        if (desc === undefined)
          throw new Error(`BUG: range constructor kernel of no range type ${id}`);
        elem = rangeElemOf(desc);
      }
      return { kind: "rangeCtor", elem, args: c.args! };
    };
  };
  const m = new Map<string, KernelBinder>([
    ["i32range_ctor", rangeCtor("i32range")],
    ["i32range_ctor_flags", rangeCtor("i32range")],
    ["i64range_ctor", rangeCtor("i64range")],
    ["i64range_ctor_flags", rangeCtor("i64range")],
    ["numrange_ctor", rangeCtor("numrange")],
    ["numrange_ctor_flags", rangeCtor("numrange")],
    ["tsrange_ctor", rangeCtor("tsrange")],
    ["tsrange_ctor_flags", rangeCtor("tsrange")],
    ["tstzrange_ctor", rangeCtor("tstzrange")],
    ["tstzrange_ctor_flags", rangeCtor("tstzrange")],
    ["daterange_ctor", rangeCtor("daterange")],
    ["daterange_ctor_flags", rangeCtor("daterange")],
    ["jsonb_set", jsonSet("set", false)],
    ["jsonb_set_lax", jsonSet("set", true)],
    ["jsonb_insert", jsonSet("insert", false)],
    ["json_object", jsonObject(true)],
    ["json_object_pairs", jsonObject(true)],
    ["jsonb_object", jsonObject(false)],
    ["jsonb_object_pairs", jsonObject(false)],
    ["jsonb_path_exists", jsonpathFn("exists", false)],
    ["jsonb_path_exists_tz", jsonpathFn("exists", true)],
    ["jsonb_path_match", jsonpathFn("match", false)],
    ["jsonb_path_match_tz", jsonpathFn("match", true)],
    ["jsonb_path_query_array", jsonpathFn("queryArray", false)],
    ["jsonb_path_query_array_tz", jsonpathFn("queryArray", true)],
    ["jsonb_path_query_first", jsonpathFn("queryFirst", false)],
    ["jsonb_path_query_first_tz", jsonpathFn("queryFirst", true)],
    ["any_concat", variadicFn("concat")],
    ["any_concat_ws", variadicFn("concat_ws")],
    ["any_format", variadicFn("format")],
    ["text_format", variadicFn("format")],
    ["any_num_nulls", variadicFn("num_nulls")],
    ["any_num_nonnulls", variadicFn("num_nonnulls")],
    ["regexp_match", regexFn("match", -1)],
    ["regexp_match_flags", regexFn("match", 2)],
    ["regexp_split_to_array", regexFn("split_to_array", -1)],
    ["regexp_split_to_array_flags", regexFn("split_to_array", 2)],
    ["regexp_replace", regexFn("replace", -1)],
    ["regexp_replace_flags", regexFn("replace", 3)],
    ["regexp_like", regexFn("like", -1)],
    ["regexp_like_flags", regexFn("like", 2)],
    ["regexp_count", regexFn("count", -1)],
    ["regexp_count_start", regexFn("count", -1)],
    ["regexp_count_flags", regexFn("count", 3)],
    ["regexp_substr", regexFn("substr", -1)],
    ["regexp_substr_start", regexFn("substr", -1)],
    ["regexp_substr_n", regexFn("substr", -1)],
    ["regexp_substr_flags", regexFn("substr", 4)],
    ["regexp_substr_subexpr", regexFn("substr", 4)],
    ["regexp_instr", regexFn("instr", -1)],
    ["regexp_instr_start", regexFn("instr", -1)],
    ["regexp_instr_n", regexFn("instr", -1)],
    ["regexp_instr_endoption", regexFn("instr", -1)],
    ["regexp_instr_flags", regexFn("instr", 5)],
    ["regexp_instr_subexpr", regexFn("instr", 5)],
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
    m.set(`${cls}_neg`, neg);
    m.set(`${cls}_abs`, sfKernel("abs", null));
    m.set(`${cls}_and`, sfKernel("bitand", null));
    m.set(`${cls}_or`, sfKernel("bitor", null));
    m.set(`${cls}_xor`, sfKernel("bitxor", null));
    m.set(`${cls}_not`, sfKernel("bitnot", null));
    m.set(`${cls}_shl`, sfKernel("shl", null));
    m.set(`${cls}_shr`, sfKernel("shr", null));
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
        operand: callArg(c, 0),
      }));
    }
  }
  for (const [name, b] of operatorRowBinders(arith, neg)) m.set(name, b);
  return m;
})();

// operatorRowBinders binds the kernels of the catalog's operator rows (kernels.toml's row kernels,
// builtin-registration.md §7 step 6c item 1 (b)) to the node each operator has always built: the
// comparison, connective, null-test, arithmetic, concatenation and containment nodes. arith and neg
// are the integer kernels' arithmetic binders, which the other arithmetic families share. A
// comparison's collation and a negated form's flag (NOT LIKE, !~) are the call's, set by its
// resolver on the bound node. Each node is built with the properties, in the order, its resolver
// built it with. Mirrors impl/go/engine_kernel.go operatorRowBinders.
function operatorRowBinders(
  arith: (op: BinaryOp) => KernelBinder,
  neg: KernelBinder,
): Map<string, KernelBinder> {
  const compare =
    (op: BinaryOp): KernelBinder =>
    (c) => ({ kind: "compare", op, lhs: callArg(c, 0), rhs: callArg(c, 1), collation: null });
  const distinct =
    (negated: boolean): KernelBinder =>
    (c) => ({ kind: "distinct", lhs: callArg(c, 0), rhs: callArg(c, 1), negated });
  const connective =
    (kind: "and" | "or"): KernelBinder =>
    (c) => ({ kind, lhs: callArg(c, 0), rhs: callArg(c, 1) });
  const isNull =
    (negated: boolean): KernelBinder =>
    (c) => ({ kind: "isNull", operand: callArg(c, 0), negated });
  const like =
    (insensitive: boolean): KernelBinder =>
    (c) => ({ kind: "like", lhs: callArg(c, 0), rhs: callArg(c, 1), negated: false, insensitive });
  // A regular-expression match precompiles a constant pattern at resolve (regex.md §5).
  const regex =
    (insensitive: boolean): KernelBinder =>
    (c) =>
      regexMatchNode(c.scope!, callArg(c, 0), callArg(c, 1), insensitive, false, c.params!);
  // A function's call (array_append(xs, x)) is an immutable call; the operator's (xs || x) node is
  // as it was.
  const arrayFn =
    (func: ArrayFuncName): KernelBinder =>
    (c) =>
      c.args !== null
        ? { kind: "arrayFunc", func, args: [c.args[0]!, c.args[1]!], immutableCall: true }
        : { kind: "arrayFunc", func, args: [callArg(c, 0), callArg(c, 1)] };
  const rangeOp =
    (op: RangeOpName): KernelBinder =>
    (c) => ({ kind: "rangeOp", op, args: [callArg(c, 0), callArg(c, 1)], elem: c.elem! });
  const rangeSetOp =
    (op: RangeSetOpName): KernelBinder =>
    (c) => ({ kind: "rangeSetOp", op, args: [callArg(c, 0), callArg(c, 1)] });
  const rangeFn =
    (func: RangeFuncName): KernelBinder =>
    (c) => ({ kind: "rangeFunc", func, args: [callArg(c, 0)] });
  // arrayCall is an array function's call (array_length(xs, 1)), every argument its operand, an
  // immutable call when the kernel is.
  const arrayCall =
    (func: ArrayFuncName): KernelBinder =>
    (c) => ({
      kind: "arrayFunc",
      func,
      args: c.args!,
      immutableCall: c.k.volatility === "immutable",
    });
  // enumFn is an enum support function's call (enum.md §6), at the call's bound enum.
  const enumFn =
    (func: EnumFunc): KernelBinder =>
    (c) => {
      let ty: EnumType | null = null;
      for (const t of c.tys!) {
        if (t.kind === "enum") {
          ty = t.t;
          break;
        }
      }
      return { kind: "enumFunc", func, ty: ty!, args: c.args! };
    };
  const m = new Map<string, KernelBinder>([
    ["boolean_and", connective("and")],
    ["boolean_or", connective("or")],
    ["boolean_not", (c) => ({ kind: "not", operand: callArg(c, 0) })],
    ["text_like", like(false)],
    ["text_ilike", like(true)],
    ["text_regex_match", regex(false)],
    ["text_regex_imatch", regex(true)],
    ["any_is_null", isNull(false)],
    ["any_is_not_null", isNull(true)],
    ["bytea_concat", sfKernel("bytea_concat", null)],
    ["array_cat", arrayFn("array_cat")],
    ["array_append", arrayFn("array_append")],
    ["array_prepend", arrayFn("array_prepend")],
    ["array_contains", arrayFn("contains")],
    ["array_contained_by", arrayFn("contained_by")],
    ["array_overlaps", arrayFn("overlaps")],
    ["range_contains", rangeOp("contains")],
    ["range_contains_elem", rangeOp("containsElem")],
    ["range_contained_by", rangeOp("containedBy")],
    ["range_elem_contained_by", rangeOp("elemContainedBy")],
    ["range_overlaps", rangeOp("overlaps")],
    ["range_strictly_left", rangeOp("before")],
    ["range_strictly_right", rangeOp("after")],
    ["range_not_extend_right", rangeOp("overleft")],
    ["range_not_extend_left", rangeOp("overright")],
    ["range_adjacent", rangeOp("adjacent")],
    ["range_union", rangeSetOp("union")],
    ["range_difference", rangeSetOp("difference")],
    ["range_intersect", rangeSetOp("intersect")],
    // The range accessors (builtin-registration.md §7 step 6c item 4).
    ["range_lower", rangeFn("lower")],
    ["range_upper", rangeFn("upper")],
    ["range_isempty", rangeFn("isempty")],
    ["range_lower_inc", rangeFn("lower_inc")],
    ["range_upper_inc", rangeFn("upper_inc")],
    ["range_lower_inf", rangeFn("lower_inf")],
    ["range_upper_inf", rangeFn("upper_inf")],
    ["range_merge", rangeSetOp("merge")],
    // The enum support functions (enum.md §6), at the call's bound enum.
    ["enum_first_label", enumFn("first")],
    ["enum_last_label", enumFn("last")],
    ["enum_range_all", enumFn("range")],
    ["enum_range_between", enumFn("rangeBetween")],
    // The array functions (array-functions.md), each the node of its function.
    ["array_ndims", arrayCall("array_ndims")],
    ["array_length", arrayCall("array_length")],
    ["array_lower", arrayCall("array_lower")],
    ["array_upper", arrayCall("array_upper")],
    ["array_cardinality", arrayCall("cardinality")],
    ["array_dims", arrayCall("array_dims")],
    ["array_remove", arrayCall("array_remove")],
    ["array_replace", arrayCall("array_replace")],
    ["array_position", arrayCall("array_position")],
    ["array_position_from", arrayCall("array_position")],
    ["array_to_string", arrayCall("array_to_string")],
    ["array_to_string_null", arrayCall("array_to_string")],
    ["array_positions", arrayCall("array_positions")],
    ["string_to_array", arrayCall("string_to_array")],
    ["string_to_array_null", arrayCall("string_to_array")],
  ]);
  // The comparisons, one kernel per family and operator.
  const cmps: [string, KernelBinder][] = [
    ["eq", compare("eq")],
    ["ne", compare("ne")],
    ["lt", compare("lt")],
    ["gt", compare("gt")],
    ["le", compare("le")],
    ["ge", compare("ge")],
    ["is_distinct_from", distinct(false)],
    ["is_not_distinct_from", distinct(true)],
  ];
  for (const fam of [
    "integer",
    "text",
    "boolean",
    "decimal",
    "bytea",
    "uuid",
    "timestamp",
    "timestamptz",
    "interval",
    "float",
  ]) {
    for (const [name, bind] of cmps) m.set(`${fam}_${name}`, bind);
  }
  // The arithmetic of the other families: each the integer kernels' node, at the call's result
  // type.
  for (const fam of ["decimal", "float"]) {
    m.set(`${fam}_add`, arith("add"));
    m.set(`${fam}_sub`, arith("sub"));
    m.set(`${fam}_mul`, arith("mul"));
    m.set(`${fam}_div`, arith("div"));
    m.set(`${fam}_mod`, arith("mod"));
    m.set(`${fam}_neg`, neg);
  }
  m.set("interval_neg", neg);
  for (const name of [
    "interval_add",
    "timestamp_add_interval",
    "interval_add_timestamp",
    "timestamptz_add_interval",
    "interval_add_timestamptz",
    "date_add_integer",
    "integer_add_date",
    "date_add_interval",
    "interval_add_date",
    "time_add_interval",
    "interval_add_time",
    "date_add_time",
    "time_add_date",
  ]) {
    m.set(name, arith("add"));
  }
  for (const name of [
    "interval_sub",
    "timestamp_sub_interval",
    "timestamptz_sub_interval",
    "timestamp_sub",
    "timestamptz_sub",
    "date_sub_integer",
    "date_sub",
    "date_sub_interval",
    "time_sub",
    "time_sub_interval",
  ]) {
    m.set(name, arith("sub"));
  }
  for (const name of ["interval_mul", "mul_d_interval"]) {
    m.set(name, arith("mul"));
  }
  m.set("interval_div", arith("div"));
  return m;
}

// RowKernel is an engine kernel implementing a catalog row (kernels.toml builtin,
// builtin-registration.md §7 step 6c item 1): at the argument types `types`, or at every type tuple
// of the row when `types` is null (a whole-row entry, by families).
export interface RowKernel {
  readonly kernel: EngineKernelRow;
  readonly bind: KernelBinder;
  readonly types: readonly HostSig[] | null;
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
  const windows = new Map<WindowDesc, WindowKernel[]>();
  const aggregates = new Map<AggregateDesc, AggregateKernel[]>();
  const hand = new Map<string, AggregateKernel[]>();
  for (const k of ENGINE_KERNEL_ROWS) {
    if (k.window === true) {
      attachWindowKernel(t, k, windows);
      continue;
    }
    if (k.aggregate === true) {
      attachAggregateKernel(t, k, aggregates, hand);
      continue;
    }
    // A set-returning kernel backs a set-returning registration (reserved_set_functions.ts), never
    // a row.
    if (k.setReturning === true) continue;
    const bind = ENGINE_KERNEL_BINDERS.get(k.name)!;
    for (const b of k.builtin) {
      const rows = t.namedRows(b.name);
      // An entry names a function row when it says so (kind = "function"), or when no operator row
      // shares its name (an operator's internal name, div or mod, is the operator's otherwise).
      const fn = b.function === true || rows.every((o) => o.kind === "function");
      for (const o of rows) {
        if (o.argFamilies.length !== b.types.length || (o.kind === "function") !== fn) continue;
        if (b.families) {
          if (o.argFamilies.every((f, j) => f === b.types[j]))
            attach(o, { kernel: k, bind, types: null });
          continue;
        }
        const types: HostSig[] = [];
        let match = true;
        for (let j = 0; j < b.types.length; j++) {
          const sig = builtinSigNamed(b.types[j]!);
          if (sig === undefined) {
            throw new Error(`BUG: kernels.toml ${k.name} names unknown type ${b.types[j]}`);
          }
          types.push(sig);
          match &&= slotMatches(o.argFamilies[j]!, sigResolved(sig));
        }
        // A row narrowed to exact argument types (catalog.toml arg_types) runs at those alone.
        if (match && (o.argTypes === undefined || sameStrings(o.argTypes, b.types))) {
          attach(o, { kernel: k, bind, types });
        }
      }
    }
  }
  t.windowKernels = windows;
  t.aggregateKernels = aggregates;
  t.handAggregates = hand;
  t.rowKernels = out;
  return out;
}

// sameStrings reports two lists of the same strings in the same order.
function sameStrings(a: readonly string[], b: readonly string[]): boolean {
  return a.length === b.length && a.every((x, i) => x === b[i]);
}

// WINDOW_KERNEL_PLANS binds each window kernel (kernels.toml window = true, the arms of the
// catalog's [[window]] rows, builtin-registration.md §7 step 6c item 1 (c)) to the window plan the
// window stage computes it by. A test checks that these and ENGINE_KERNEL_BINDERS together bind
// exactly the catalog's kernels.
export const WINDOW_KERNEL_PLANS: ReadonlyMap<string, WindowPlan> = new Map<string, WindowPlan>([
  ["window_row_number", "rowNumber"],
  ["window_rank", "rank"],
  ["window_dense_rank", "denseRank"],
  ["window_percent_rank", "percentRank"],
  ["window_cume_dist", "cumeDist"],
  ["window_ntile", "ntile"],
  ["window_lag", "lag"],
  ["window_lag_with_offset", "lag"],
  ["window_lag_with_offset_and_default", "lag"],
  ["window_lead", "lead"],
  ["window_lead_with_offset", "lead"],
  ["window_lead_with_offset_and_default", "lead"],
  ["window_first_value", "firstValue"],
  ["window_last_value", "lastValue"],
  ["window_nth_value", "nthValue"],
]);

// WindowKernel is the window kernel implementing one call form of a [[window]] row, by its arity
// (kernels.toml builtin; builtin-registration.md §7 step 6c item 1 (c)): the plan the window stage
// runs it by and the result type it fixes, null when the kernel's result is polymorphic (its value
// argument's type).
export interface WindowKernel {
  readonly kernel: EngineKernelRow;
  readonly arity: number;
  readonly plan: WindowPlan;
  readonly result: ResolvedType | null;
}

// attachWindowKernel attaches window kernel k to the [[window]] row call forms its builtin entries
// name (into windows), by each form's arity; verify.rb check 28 holds that every form has exactly
// one.
function attachWindowKernel(
  t: ReservedTier,
  k: EngineKernelRow,
  windows: Map<WindowDesc, WindowKernel[]>,
): void {
  const plan = WINDOW_KERNEL_PLANS.get(k.name);
  if (plan === undefined) throw new Error(`BUG: window kernel ${k.name} has no window plan`);
  let result: ResolvedType | null = null;
  if (k.result.polymorphic === undefined) {
    const sig = builtinSigNamed(k.result.builtins[0]!);
    if (sig === undefined) {
      throw new Error(`BUG: window kernel ${k.name} returns unknown type ${k.result.builtins[0]}`);
    }
    result = sigResolved(sig);
  }
  const wk: WindowKernel = { kernel: k, arity: k.args.length, plan, result };
  for (const b of k.builtin) {
    for (const w of t.windows) {
      if (w.name !== b.name) continue;
      const list = windows.get(w);
      if (list === undefined) windows.set(w, [wk]);
      else list.push(wk);
    }
  }
}

// Look up the window kernel of row w of tier t's call form of arity args.
export function findWindowKernel(
  t: ReservedTier,
  w: WindowDesc,
  args: number,
): WindowKernel | undefined {
  if (t.windowKernels === null) attachRowKernels(t);
  const kernels = t.windowKernels!.get(w);
  if (kernels !== undefined) {
    for (const wk of kernels) if (wk.arity === args) return wk;
  }
  return undefined;
}

// windowKernelAt is the window kernel of a call whose arity has already been checked.
export function windowKernelAt(t: ReservedTier, w: WindowDesc, args: number): WindowKernel {
  const wk = findWindowKernel(t, w, args);
  if (wk !== undefined) return wk;
  throw new Error(`BUG: catalog window function ${w.name} has no kernel of its call form`);
}

// AggregateKernelPlan is the accumulator an aggregate kernel is folded by: its plan, the float width
// a float sum's or average's canonical fold rounds at, and the JSON aggregates' flags (json: the json
// rather than the jsonb result; strict: json[b]_agg_strict's skipping of a NULL row; unique:
// json[b]_object_agg_unique's duplicate-key error).
export interface AggregateKernelPlan {
  readonly plan: AggPlan;
  readonly floatWidth?: ScalarType;
  readonly json?: JsonAggFlags;
  readonly unique?: boolean;
}

const JSONB_AGG: JsonAggFlags = { asJson: false, strict: false };
const JSON_AGG: JsonAggFlags = { asJson: true, strict: false };
const JSONB_AGG_STRICT: JsonAggFlags = { asJson: false, strict: true };
const JSON_AGG_STRICT: JsonAggFlags = { asJson: true, strict: true };

// AGGREGATE_KERNEL_PLANS binds each aggregate kernel (kernels.toml aggregate = true, the arms of the
// catalog's [[aggregate]] rows and the hand-resolved aggregates, builtin-registration.md §7 step 6c
// item 1 (c), §8 item 12 (a)) to the accumulator plan the aggregation and window stages fold it by.
// A test checks that these, WINDOW_KERNEL_PLANS and ENGINE_KERNEL_BINDERS together bind exactly the
// catalog's kernels.
export const AGGREGATE_KERNEL_PLANS: ReadonlyMap<string, AggregateKernelPlan> = new Map<
  string,
  AggregateKernelPlan
>([
  ["star_count", { plan: "countStar" }],
  ["any_count", { plan: "count" }],
  ["int16_sum", { plan: "sumInt" }],
  ["int32_sum", { plan: "sumInt" }],
  ["int64_sum", { plan: "sumDecimal" }],
  ["decimal_sum", { plan: "sumDecimal" }],
  ["float32_sum", { plan: "sumFloat", floatWidth: "f32" }],
  ["float64_sum", { plan: "sumFloat", floatWidth: "f64" }],
  ["integer_avg", { plan: "avg" }],
  ["decimal_avg", { plan: "avg" }],
  ["float32_avg", { plan: "avgFloat", floatWidth: "f32" }],
  ["float64_avg", { plan: "avgFloat", floatWidth: "f64" }],
  ["any_min", { plan: "min" }],
  ["any_max", { plan: "max" }],
  ["boolean_bool_and", { plan: "boolAnd" }],
  ["boolean_bool_or", { plan: "boolOr" }],
  ["int16_bit_and", { plan: "bitAnd" }],
  ["int32_bit_and", { plan: "bitAnd" }],
  ["int64_bit_and", { plan: "bitAnd" }],
  ["int16_bit_or", { plan: "bitOr" }],
  ["int32_bit_or", { plan: "bitOr" }],
  ["int64_bit_or", { plan: "bitOr" }],
  ["int16_bit_xor", { plan: "bitXor" }],
  ["int32_bit_xor", { plan: "bitXor" }],
  ["int64_bit_xor", { plan: "bitXor" }],
  ["text_string_agg", { plan: "stringAgg" }],
  ["bytea_string_agg", { plan: "stringAgg" }],
  ["integer_var_pop", { plan: "varPop" }],
  ["decimal_var_pop", { plan: "varPop" }],
  ["float_var_pop", { plan: "varPopFloat" }],
  ["integer_var_samp", { plan: "varSamp" }],
  ["decimal_var_samp", { plan: "varSamp" }],
  ["float_var_samp", { plan: "varSampFloat" }],
  ["integer_stddev_pop", { plan: "stddevPop" }],
  ["decimal_stddev_pop", { plan: "stddevPop" }],
  ["float_stddev_pop", { plan: "stddevPopFloat" }],
  ["integer_stddev_samp", { plan: "stddevSamp" }],
  ["decimal_stddev_samp", { plan: "stddevSamp" }],
  ["float_stddev_samp", { plan: "stddevSampFloat" }],
  ["numeric_covar_pop", { plan: "covarPop" }],
  ["numeric_covar_samp", { plan: "covarSamp" }],
  ["numeric_corr", { plan: "corr" }],
  ["numeric_regr_count", { plan: "regrCount" }],
  ["numeric_regr_avgx", { plan: "regrAvgx" }],
  ["numeric_regr_avgy", { plan: "regrAvgy" }],
  ["numeric_regr_sxx", { plan: "regrSxx" }],
  ["numeric_regr_syy", { plan: "regrSyy" }],
  ["numeric_regr_sxy", { plan: "regrSxy" }],
  ["numeric_regr_slope", { plan: "regrSlope" }],
  ["numeric_regr_intercept", { plan: "regrIntercept" }],
  ["numeric_regr_r2", { plan: "regrR2" }],
  ["any_array_agg", { plan: "arrayAgg" }],
  ["any_jsonb_agg", { plan: "jsonAgg", json: JSONB_AGG }],
  ["any_json_agg", { plan: "jsonAgg", json: JSON_AGG }],
  ["any_jsonb_agg_strict", { plan: "jsonAgg", json: JSONB_AGG_STRICT }],
  ["any_json_agg_strict", { plan: "jsonAgg", json: JSON_AGG_STRICT }],
  // The hand-resolved aggregates (no [[aggregate]] row).
  ["any_mode", { plan: "mode" }],
  ["any_percentile_disc", { plan: "percentileDisc" }],
  ["any_percentile_disc_multi", { plan: "percentileDisc" }],
  ["numeric_percentile_cont", { plan: "percentileCont" }],
  ["numeric_percentile_cont_multi", { plan: "percentileCont" }],
  ["interval_percentile_cont", { plan: "orderedSetContInterval" }],
  ["interval_percentile_cont_multi", { plan: "orderedSetContInterval" }],
  ["any_hypothetical_rank", { plan: "hypoRank" }],
  ["any_hypothetical_dense_rank", { plan: "hypoDenseRank" }],
  ["any_hypothetical_percent_rank", { plan: "hypoPercentRank" }],
  ["any_hypothetical_cume_dist", { plan: "hypoCumeDist" }],
  ["any_json_object_agg", { plan: "jsonObjectAgg", json: JSON_AGG, unique: false }],
  ["any_jsonb_object_agg", { plan: "jsonObjectAgg", json: JSONB_AGG, unique: false }],
  ["any_json_object_agg_unique", { plan: "jsonObjectAgg", json: JSON_AGG, unique: true }],
  ["any_jsonb_object_agg_unique", { plan: "jsonObjectAgg", json: JSONB_AGG, unique: true }],
]);

// KernelArgSlot is an aggregate kernel's argument slot as a hand-resolved aggregate's call is
// matched against it: a pseudo-type (poly), or the built-in types it lists, each an array of the
// type when array.
export interface KernelArgSlot {
  readonly poly: string | undefined;
  readonly types: readonly HostSig[];
  readonly array: boolean;
}

// AggregateKernel is the aggregate kernel implementing an [[aggregate]] row, whole or at the exact
// argument types its builtin entry names (types, null for a whole-row kernel), or a hand-resolved
// aggregate's kernel, matched by its slots (kernels.toml builtin; builtin-registration.md §7 step 6c
// item 1 (c)): the accumulator it is folded by and, unless the kernel's result is polymorphic
// (resultPoly, its pseudo-type), the result type it fixes. Its state is the engine's (§8 item 12 (a)).
export interface AggregateKernel {
  readonly kernel: EngineKernelRow;
  readonly types: readonly HostSig[] | null;
  readonly acc: AggregateKernelPlan;
  readonly result: ResolvedType | null;
  readonly resultPoly: string | undefined;
  // slots are a hand-resolved aggregate's kernel's argument slots; null on a row's kernel.
  readonly slots: readonly KernelArgSlot[] | null;
}

// kernelTypeOf is the resolved type a kernels.toml type name spells: a scalar id, or "T[]" an array
// of one.
function kernelTypeOf(kernel: string, name: string): ResolvedType {
  const array = name.endsWith("[]");
  const sig = builtinSigNamed(array ? name.slice(0, -2) : name);
  if (sig === undefined) throw new Error(`BUG: kernels.toml ${kernel} names unknown type ${name}`);
  const t = sigResolved(sig);
  return array ? { kind: "array", elem: t } : t;
}

// newKernelArgSlot is kernel's argument slot s (kernels.toml: a pseudo-type, or types each a scalar
// id or, all of them, an array of one, "f64[]").
function newKernelArgSlot(kernel: string, s: KernelSlotRow): KernelArgSlot {
  const types: HostSig[] = [];
  let array = false;
  for (const b of s.builtins) {
    array = b.endsWith("[]");
    const sig = builtinSigNamed(array ? b.slice(0, -2) : b);
    if (sig === undefined) throw new Error(`BUG: kernels.toml ${kernel} names unknown type ${b}`);
    types.push(sig);
  }
  return { poly: s.polymorphic, types, array };
}

// newAggregateKernel is aggregate kernel k as a call binds it: its accumulator plan and its result,
// a fixed type or the polymorphic pseudo-type its call decides (types and slots null: the kernel of a
// host aggregate naming it, extensibility.md §4.2.5).
export function newAggregateKernel(k: EngineKernelRow): AggregateKernel {
  const acc = AGGREGATE_KERNEL_PLANS.get(k.name);
  if (acc === undefined) throw new Error(`BUG: aggregate kernel ${k.name} has no accumulator plan`);
  const resultPoly = k.result.polymorphic;
  const result = resultPoly === undefined ? kernelTypeOf(k.name, k.result.builtins[0]!) : null;
  return { kernel: k, types: null, acc, result, resultPoly, slots: null };
}

// attachAggregateKernel attaches aggregate kernel k to the [[aggregate]] rows its builtin entries
// name (into aggregates): an entry by families to the row of its name with exactly those argument
// families, one by types to the row of its name whose families admit them (verify.rb check 28 holds
// that every argument type tuple of every row has exactly one); a name-only entry (a hand-resolved
// aggregate's) into hand under the name, with its parsed slots.
function attachAggregateKernel(
  t: ReservedTier,
  k: EngineKernelRow,
  aggregates: Map<AggregateDesc, AggregateKernel[]>,
  hand: Map<string, AggregateKernel[]>,
): void {
  const { acc, result, resultPoly } = newAggregateKernel(k);
  const push = <K>(m: Map<K, AggregateKernel[]>, key: K, ak: AggregateKernel): void => {
    const list = m.get(key);
    if (list === undefined) m.set(key, [ak]);
    else list.push(ak);
  };
  for (const b of k.builtin) {
    if (!b.families && b.types.length === 0) {
      // A hand-resolved aggregate's kernel ({ name } alone): matched by its slots at the call.
      const slots = k.args.map((s) => newKernelArgSlot(k.name, s));
      push(hand, b.name, { kernel: k, types: null, acc, result, resultPoly, slots });
      continue;
    }
    let types: HostSig[] | null = null;
    if (!b.families) {
      types = b.types.map((name) => {
        const sig = builtinSigNamed(name);
        if (sig === undefined)
          throw new Error(`BUG: kernels.toml ${k.name} names unknown type ${name}`);
        return sig;
      });
    }
    for (const a of t.aggregates) {
      if (a.name !== b.name || a.argFamilies.length !== b.types.length) continue;
      if (types === null) {
        if (a.argFamilies.every((f, j) => f === b.types[j]))
          push(aggregates, a, { kernel: k, types: null, acc, result, resultPoly, slots: null });
      } else if (slotMatches(a.argFamilies[0]!, sigResolved(types[0]!))) {
        push(aggregates, a, { kernel: k, types, acc, result, resultPoly, slots: null });
      }
    }
  }
}

const NO_AGGREGATE_KERNELS: readonly AggregateKernel[] = [];

// aggregateKernelAt is the aggregate kernel of row a of tier t at argument type ty (its first
// argument's; every row whose kernels name exact types has one argument): the row's whole-row
// kernel, or the one naming ty's type.
export function aggregateKernelAt(
  t: ReservedTier,
  a: AggregateDesc,
  ty: ResolvedType,
): AggregateKernel {
  if (t.aggregateKernels === null) attachRowKernels(t);
  const kernels = t.aggregateKernels!.get(a) ?? NO_AGGREGATE_KERNELS;
  if (kernels.length === 1 && kernels[0]!.types === null) return kernels[0]!;
  const sig = sigOfResolved(ty);
  for (const ak of kernels) {
    if (ak.types !== null && sig !== null && sigEqual(ak.types[0]!, sig)) return ak;
  }
  throw new Error(`BUG: catalog aggregate ${a.name} has no kernel at ${JSON.stringify(ty)}`);
}

// aggregateKernelsOf is the aggregate kernels attached to row a of tier t (for the tests).
export function aggregateKernelsOf(t: ReservedTier, a: AggregateDesc): readonly AggregateKernel[] {
  if (t.aggregateKernels === null) attachRowKernels(t);
  return t.aggregateKernels!.get(a) ?? NO_AGGREGATE_KERNELS;
}

// bindAggregateKernel is the accumulator plan, result type, float width and JSON flags of a call of
// kernel ak whose (first) argument has type ty, as a registration naming the kernel would bind it:
// the engine's own accumulator, with no callback. An anyelement result is ty; an anyarray one
// (array_agg's) is the array of ty, or ty itself over an array input, which the array form's
// accumulator stacks one dimension deeper (PostgreSQL's array_agg(anyarray), arrays being
// dimension-agnostic, array.md).
export function bindAggregateKernel(
  ak: AggregateKernel,
  ty: ResolvedType,
): [AggPlan, ResolvedType, ScalarType | undefined, JsonAggFlags | undefined] {
  const acc = ak.acc;
  if (ak.result !== null) return [acc.plan, ak.result, acc.floatWidth, acc.json];
  if (ak.resultPoly === "anyarray") {
    if (acc.plan === "arrayAgg" && ty.kind === "array")
      return ["arrayAggArray", ty, acc.floatWidth, acc.json];
    return [acc.plan, { kind: "array", elem: ty }, acc.floatWidth, acc.json];
  }
  return [acc.plan, ty, acc.floatWidth, acc.json];
}

// argSlotAdmits reports whether an argument of type ty meets slot s: any type an "any" or
// anyelement slot, an array an anyarray slot, and otherwise one of the listed types (or an array of
// one).
function argSlotAdmits(s: KernelArgSlot, ty: ResolvedType): boolean {
  if (s.poly === "any" || s.poly === "anyelement") return true;
  if (s.poly === "anyarray") return ty.kind === "array";
  if (s.array) {
    if (ty.kind !== "array") return false;
    ty = ty.elem;
  } else if (ty.kind === "array") return false;
  let want: HostSig;
  switch (ty.kind) {
    case "int":
    case "float":
      want = ty.ty;
      break;
    case "decimal":
      want = "decimal";
      break;
    case "host":
      // A built-in with no scalar member (interval): its entry (builtin-registration.md §3.6 item 5).
      if (!ty.t.preloaded()) return false;
      want = ty.t;
      break;
    default:
      return false;
  }
  return s.types.some((t) => t === want);
}

// aggregateKernelAdmits reports whether a hand-resolved aggregate's kernel ak takes a call of
// argument types args (an ordered-set aggregate's direct arguments, then its aggregated ones): one
// per slot, or, for a VARIADIC "any" hypothetical-set kernel, as many direct arguments as
// aggregated, at least one each.
function aggregateKernelAdmits(ak: AggregateKernel, args: readonly ResolvedType[]): boolean {
  const slots = ak.slots!;
  if (ak.kernel.variadic === true) {
    if (args.length === 0 || args.length % 2 !== 0) return false;
    const half = args.length / 2;
    for (let i = 0; i < args.length; i++) {
      if (!argSlotAdmits(slots[i < half ? 0 : 1]!, args[i]!)) return false;
    }
    return true;
  }
  if (args.length !== slots.length) return false;
  for (let i = 0; i < args.length; i++) if (!argSlotAdmits(slots[i]!, args[i]!)) return false;
  return true;
}

// handAggregateKernels is the aggregate kernels of hand-resolved aggregate name of tier t (one with
// no [[aggregate]] row: the ordered-set and hypothetical-set aggregates, json[b]_object_agg[_unique]),
// in kernels.toml order; empty for any other name.
export function handAggregateKernels(t: ReservedTier, name: string): readonly AggregateKernel[] {
  if (t.handAggregates === null) attachRowKernels(t);
  return t.handAggregates!.get(name) ?? NO_AGGREGATE_KERNELS;
}

// isPlainHandAggregate reports a hand-resolved aggregate of tier t that is neither ordered-set nor
// hypothetical-set: json[b]_object_agg[_unique], whose kernels take a (key, value) pair.
export function isPlainHandAggregate(t: ReservedTier, name: string): boolean {
  const ks = handAggregateKernels(t, name);
  return ks.length > 0 && (ks[0]!.kernel.directArgs ?? -1) < 0;
}

// handAggregateKernel is the aggregate kernel of hand-resolved aggregate name of tier t whose slots
// admit the call's argument types args (an ordered-set aggregate's direct arguments, then its
// aggregated ones), in kernels.toml order; null when none does.
export function handAggregateKernel(
  t: ReservedTier,
  name: string,
  args: readonly ResolvedType[],
): AggregateKernel | null {
  for (const ak of handAggregateKernels(t, name)) if (aggregateKernelAdmits(ak, args)) return ak;
  return null;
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
    for (let j = 0; match && j < tys.length; j++) {
      const sig = sigOfResolved(tys[j]!);
      match = sig !== null && sigEqual(sig, types[j]!);
    }
    if (match) return rk;
  }
  return null;
}

// rowKernels is the engine kernels implementing row o of tier t, in kernels.toml order.
function rowKernelsOf(t: ReservedTier, o: OperatorDesc): readonly RowKernel[] {
  return (t.rowKernels ?? attachRowKernels(t)).get(o) ?? NO_ROW_KERNELS;
}

// soleKernel is the kernel of operator row name of tier t, the name's only row (the connectives, the
// null tests, LIKE and the regular-expression matches): its resolver has already checked the
// operands.
export function soleKernel(t: ReservedTier, name: string): RowKernel {
  const rows = t.namedRows(name);
  const kernels = rows.length === 1 ? rowKernelsOf(t, rows[0]!) : NO_ROW_KERNELS;
  if (kernels.length !== 1) {
    throw new Error(`BUG: catalog operator ${name} is not one row with one kernel`);
  }
  return kernels[0]!;
}

// bindOperator binds an operator row's kernel over its resolved operands (rhs null for a unary row)
// at the call's result type (null when the node carries none), as a registration naming the kernel
// would be bound: the operator's own node (builtin-registration.md §7 step 6c item 1 (b)). elem is a
// range operator's element type. Only the regular-expression matches' binders read scope and params
// (and may throw); the others take null.
export function bindOperator(
  rk: RowKernel,
  lhs: RExpr,
  rhs: RExpr | null,
  result: ScalarType | null,
  elem: RangeElem | null,
  scope: Scope | null,
  params: ParamTypes | null,
): RExpr {
  // The call is one reused record rather than a fresh one per operator (binding the operators is on
  // every statement's planning path): a binder reads it synchronously, keeps none of it, and binds
  // no other operator, so it is never in use twice.
  const c = OPERATOR_CALL;
  c.k = rk.kernel;
  c.lhs = lhs;
  c.rhs = rhs;
  c.elem = elem;
  c.result = result;
  c.scope = scope;
  c.params = params;
  const node = rk.bind(c);
  c.lhs = c.rhs = null;
  c.scope = null;
  c.params = null;
  return node;
}

// OPERATOR_CALL is bindOperator's call record.
const OPERATOR_CALL: { -readonly [F in keyof KernelCall]: KernelCall[F] } = {
  k: ENGINE_KERNEL_ROWS[0]!,
  args: null,
  tys: null,
  lhs: null,
  rhs: null,
  elem: null,
  result: null,
  scope: null,
  params: null,
};

// KernelBinding is what a host registration naming an engine kernel adds to the built-in node it
// binds to (the node's `kreg`).
export interface KernelBinding {
  // The host function's id in the frozen registry: a persisted expression records it as a
  // dependency, and the index, CHECK and generation-expression rules read its declarations.
  readonly fn: number;
  // The bound signature for this call, including a generic registration's resolved slots.
  readonly argTypes: readonly HostSig[];
  // An entirely built-in signature needs no adaptation at a typed
  // boundary. Nominal integers use the checked carrier path instead.
  readonly usesHostTypes: boolean;
  // The call's spelling — the function name, or an operator's symbol when op — which EXPLAIN renders
  // as it renders a callback's call.
  readonly label: string;
  readonly op: boolean;
  // The declared result type when it is a host type: the node computes at the class's carrier and
  // binds the value to it, with the type's own out-of-range error.
  readonly hostResult: HostTypeEntry | null;
  // def marks a database's function definition (funcdef.ts).
  readonly def?: boolean;
  // A registered cast calls this function in a distinct binding role (format v91).
  viaCast?: boolean;
  // castKernel marks the node of a cast computed directly by a kernel (HostCastSpec.engineKernel),
  // which records no dependency.
  readonly castKernel?: boolean;
}

// kregOf is a node's kernel binding, or undefined for every node a built-in call or a callback's
// call produced.
export function kregOf(e: RExpr): KernelBinding | undefined {
  return (e as { kreg?: KernelBinding }).kreg;
}

// An index key also distinguishes a named call, a cast and each operator symbol
// that uses the same registration (indexes.md §5.1).
export function kregEqual(
  a: KernelBinding | undefined,
  b: KernelBinding | undefined,
  indexKey: boolean,
): boolean {
  if (a === undefined || b === undefined) return a === b;
  return (
    a.fn === b.fn &&
    (!indexKey || (a.op === b.op && a.label === b.label && a.viaCast === b.viaCast))
  );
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
  return intEntryValue(k.hostResult!, n);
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
  if ("args" in e) return e.args;
  if ("rhs" in e) return [e.lhs, e.rhs];
  if ("operand" in e) return [e.operand];
  if (e.kind === "casing") return [e.arg];
  return [];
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
// so the registration's facts are always exactly the kernel's. sig is the spec's resolved signature:
// a generic one's family slots meet a contract slot when every member does, and its result rule when
// the contract's result admits every type the rule can give (builtin-registration.md §7 step 6c item
// 3). While seeding, jed's own registrations (registerReservedFunctions) may name a kernel not offered
// to a host. engineSet marks a set-returning registration (registerReservedSetFunctions), which a
// set-returning kernel backs, and only it (PostgreSQL's proretset is the function's): a TABLE one's
// columns are the kernel's output columns, name for name, each type meeting its column's slot.
export function resolveEngineKernel(
  spec: HostFunctionSpec,
  sig: GenericSignature,
  seeding: boolean,
  engineSet = false,
): EngineKernelFacts {
  const name = spec.name;
  const kname = spec.engineKernel!;
  const k = engineKernelNamed(kname);
  if (k === null) {
    throw engineError(
      "undefined_function",
      `host function ${name}: engine kernel "${kname}" does not exist`,
    );
  }
  if (!k.host && !seeding) throw kernelNotOffered(k, `host function ${name}`);
  const fail = (msg: string): EngineError =>
    engineError("invalid_parameter_value", `host function ${name}: engine kernel ${k.name} ${msg}`);
  if (k.aggregate === true) {
    throw fail("is an aggregate kernel; an aggregate names it (registerAggregate's engineKernel)");
  }
  if ((k.setReturning === true) !== engineSet) {
    throw fail(
      k.setReturning === true
        ? "returns a set; a set-returning function names it"
        : "does not return a set",
    );
  }
  const slots = signatureSlots(sig);
  if (slots.length !== k.args.length) {
    throw fail(`takes ${k.args.length} arguments, not ${slots.length}`);
  }
  for (let i = 0; i < slots.length; i++) {
    const sl = slots[i]!;
    if (slotPolymorphic(sl)) {
      // A polymorphic slot (jed's own registrations only, engineKernelSignature) meets the contract
      // slot of the same pseudo-type.
      if (k.args[i]!.polymorphic !== sl.kind) {
        throw fail(
          `does not accept ${sl.kind} as argument ${i + 1} (it takes ${describeSlot(k.args[i]!)})`,
        );
      }
      continue;
    }
    if (sl.ctype !== null) {
      // A fixed container slot (jed's own registrations only: jsonb_set's text[] path) meets the
      // contract slot naming that type.
      const name = rtName(sl.ctype);
      if (!k.args[i]!.builtins.includes(name)) {
        throw fail(
          `does not accept ${name} as argument ${i + 1} (it takes ${describeSlot(k.args[i]!)})`,
        );
      }
      continue;
    }
    for (const t of slotSigTypes(sl)) {
      if (!slotAdmits(k.args[i]!, t)) {
        throw fail(
          `does not accept ${sigName(t)} as argument ${i + 1} (it takes ${describeSlot(k.args[i]!)})`,
        );
      }
    }
  }
  const kcols = k.columns ?? NO_KERNEL_COLUMNS;
  if (spec.columns !== undefined || kcols.length > 0) {
    const cols = spec.columns ?? [];
    if (cols.length !== kcols.length) {
      throw fail(`returns ${kcols.length} columns, not ${cols.length}`);
    }
    for (let i = 0; i < cols.length; i++) {
      const c = cols[i]!;
      const kc = kcols[i]!;
      if (c.name !== kc.name || !kc.slot.builtins.includes(c.type)) {
        throw fail(
          `does not return column ${c.name} ${c.type} (column ${i + 1} is ${kc.name} ${describeSlot(kc.slot)})`,
        );
      }
    }
  } else if (sig.rule !== null && sig.rule.kind === "poly") {
    if (k.result.polymorphic !== sig.rule.poly) {
      throw fail(`does not return ${sig.rule.poly} (it returns ${describeSlot(k.result)})`);
    }
  } else if (sig.rule !== null && sig.rule.kind === "fixed" && sig.rule.fixed.ctype !== null) {
    // A fixed container result (jed's own registrations only, engineKernelSignature) meets the
    // contract result naming that type.
    const name = rtName(sig.rule.fixed.ctype);
    if (!k.result.builtins.includes(name)) {
      throw fail(`does not return ${name} (it returns ${describeSlot(k.result)})`);
    }
  } else {
    for (const t of resultSigTypes(sig, slots)) {
      if (!slotAdmits(k.result, t)) {
        throw fail(`does not return ${sigName(t)} (it returns ${describeSlot(k.result)})`);
      }
    }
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

const NO_KERNEL_COLUMNS: readonly EngineKernelColumn[] = [];

// slotSigTypes is the types a concrete scalar or family slot admits: its one type, or every member of
// its family.
function slotSigTypes(sl: HostSlot): readonly HostSig[] {
  return sl.kind === "family" ? familyMembers(sl.family) : [sl.sig];
}

// resultSigTypes is the result types a function naming an engine kernel may have over its slots: its
// fixed type, an argument's types (same_as_input), or a promoted family slot's members.
function resultSigTypes(sig: GenericSignature, slots: readonly HostSlot[]): readonly HostSig[] {
  const rule = sig.rule;
  if (rule === null) return [sig.result];
  switch (rule.kind) {
    case "sameAs":
      return slotSigTypes(slots[rule.arg]!);
    case "promoted":
      for (const sl of slots) if (sl.kind === "family") return slotSigTypes(sl);
      break;
    case "fixed":
      return [rule.fixed.sig];
  }
  return [sig.result];
}
