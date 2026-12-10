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
import type { RExpr } from "./executor.ts";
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
import type { LayoutClass } from "./layout_gen.ts";
import type { ScalarType } from "./types.ts";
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

// engineKernels returns every engine kernel a host function may name, in a fixed order. The names,
// contracts and facts are jed's public API: a name, once listed, is renamed or retired only as a
// compatibility change. The result is a fresh copy.
export function engineKernels(): EngineKernelInfo[] {
  return ENGINE_KERNEL_ROWS.map((k) => ({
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

// engineKernelNamed is the kernel catalog row named name, or null.
export function engineKernelNamed(name: string): EngineKernelRow | null {
  for (const k of ENGINE_KERNEL_ROWS) if (k.name === name) return k;
  return null;
}

// A KernelBinder builds the built-in node that runs a kernel over the resolved arguments; carrier is
// the integer scalar the result is computed and range-checked at (an integer kernel's class), and is
// unused by a kernel whose result is a built-in type of its own.
type KernelBinder = (args: RExpr[], carrier: ScalarType | null) => RExpr;

// ENGINE_KERNEL_BINDERS binds every kernel of kernels.toml by name. A test checks the two agree.
export const ENGINE_KERNEL_BINDERS: ReadonlyMap<string, KernelBinder> = (() => {
  const arith =
    (op: BinaryOp): KernelBinder =>
    (a, carrier) => ({ kind: "arith", op, result: carrier!, lhs: a[0]!, rhs: a[1]! });
  const scalar =
    (
      func: "abs" | "length" | "text_concat" | "btrim" | "ltrim" | "rtrim" | "substr",
      result: ScalarType | null,
    ): KernelBinder =>
    (a, carrier) => ({
      kind: "scalarFunc",
      func,
      args: a,
      result: result ?? carrier!,
      argWidth: undefined,
      immutableCall: true,
      volatileCall: false,
    });
  const casing =
    (upper: boolean): KernelBinder =>
    (a) => ({ kind: "casing", upper, arg: a[0]! });
  const m = new Map<string, KernelBinder>([
    ["text_lower", casing(false)],
    ["text_upper", casing(true)],
    ["text_length", scalar("length", "i32")],
    ["text_concat", scalar("text_concat", "text")],
    ["text_btrim", scalar("btrim", "text")],
    ["text_ltrim", scalar("ltrim", "text")],
    ["text_rtrim", scalar("rtrim", "text")],
    ["text_substr", scalar("substr", "text")],
  ]);
  for (const cls of ["int16", "int32", "int64"]) {
    m.set(`${cls}_add`, arith("add"));
    m.set(`${cls}_sub`, arith("sub"));
    m.set(`${cls}_mul`, arith("mul"));
    m.set(`${cls}_div`, arith("div"));
    m.set(`${cls}_mod`, arith("mod"));
    m.set(`${cls}_neg`, (a, carrier) => ({ kind: "neg", result: carrier!, operand: a[0]! }));
    m.set(`${cls}_abs`, scalar("abs", null));
    for (const to of ["int16", "int32", "int64"]) {
      if (to === cls) continue;
      // An integer conversion: a cast node at the target class's carrier, whose kernel binding makes
      // it a lane-value conversion (evalKernelIntConvert).
      m.set(`${cls}_to_${to}`, (a, carrier) => ({
        kind: "cast",
        target: carrier!,
        typmod: null,
        varcharLen: null,
        temporal: null,
        operand: a[0]!,
      }));
    }
  }
  return m;
})();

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
// unknown kernel is 42883; an arity, argument or result type the contract does not admit, a fact
// declared other than the kernel's (weaker or stronger), or a declared cost is 22023. A fact left
// undeclared is the kernel's, so the registration's facts are always exactly the kernel's. argTypes
// and result are the spec's resolved types.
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
