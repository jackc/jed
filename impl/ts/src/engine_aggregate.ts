// Engine aggregate kernels named by a registration (builtin-registration.md §8 item 12 (a), §7 step
// 6c item 3; extensibility.md §4.2.5): a host aggregate whose implementation is one of jed's
// aggregate kernels (kernels.toml aggregate = true) rather than a step and a final. The kernel is the
// whole aggregate over a state the engine keeps outside the contract, so a call of such a
// registration binds the engine's own accumulator, as a call of the built-in aggregate does (D3): it
// is folded, charged, spilled and run as a window aggregate exactly as the built-in is, and pays no
// callback path (executor.ts hostAggregatePlan). Mirrors impl/go/engine_aggregate.go.

import { type EngineError, engineError } from "./errors.ts";
import {
  describeSlot,
  type EngineKernelRow,
  engineKernelNamed,
  kernelNotOffered,
  newAggregateKernel,
  slotAdmits,
} from "./engine_kernel.ts";
import type { HostFuncEntry } from "./extension.ts";
import { HostAggEntry, type HostAggregateSpec } from "./host_aggregate.ts";
import {
  concreteScalar,
  type HostSlot,
  NO_SIG,
  parseHostSlot,
  slotName,
  slotPolymorphic,
} from "./host_signature.ts";
import { type HostSig, type HostTypeEntry, sigIsHost, sigType } from "./host_type.ts";
import type { EngineKernelSlot as KernelSlotRow } from "./kernels_gen.ts";

// meetsKernelSlot reports whether a registration's slot sl meets kernel slot ks: a concrete type the
// slot admits, or the pseudo-type a polymorphic slot names.
function meetsKernelSlot(sl: HostSlot, ks: KernelSlotRow): boolean {
  if (slotPolymorphic(sl) || ks.polymorphic !== undefined) {
    return slotPolymorphic(sl) && slotName(sl) === ks.polymorphic;
  }
  return concreteScalar(sl) && slotAdmits(ks, sl.sig);
}

// resolveEngineAggregate checks host aggregate spec, which names an engine aggregate kernel, against
// the kernel's contract and facts (the registration half of registerAggregate for an aggregate naming
// a kernel): the entry binds the kernel and takes its facts (builtin-registration.md D2, D3). An
// unknown kernel is 42883; one not offered to a registration, or a host result type, 0A000; a kernel
// that is not an aggregate kernel, a step's part the kernel replaces (a step, a state type, an
// initial state, a final function, a moving or ordered-set part), a declared cost, a declared fact
// that differs from the kernel's, or an argument count or type or result type the contract does not
// admit is 22023; an unknown type name is 42704. sig resolves a polymorphic signature, as a callback
// aggregate's (resolveAggregateSignature).
export function resolveEngineAggregate(
  types: readonly HostTypeEntry[],
  spec: HostAggregateSpec,
  sig: (state: string) => { gen: HostFuncEntry; genState: HostFuncEntry } | null,
): HostAggEntry {
  const name = spec.name;
  const kname = spec.engineKernel!;
  const k = engineKernelNamed(kname);
  if (k === null) {
    throw engineError(
      "undefined_function",
      `host aggregate ${name}: engine kernel ${JSON.stringify(kname)} does not exist`,
    );
  }
  if (!k.host) throw kernelNotOffered(k, `host aggregate ${name}`);
  const fail = (msg: string): EngineError =>
    engineError(
      "invalid_parameter_value",
      `host aggregate ${name}: engine kernel ${k.name} ${msg}`,
    );
  if (k.aggregate !== true) throw fail("is not an aggregate kernel");
  if (
    spec.step !== undefined ||
    spec.laneStep !== undefined ||
    spec.state !== undefined ||
    spec.initial !== undefined ||
    spec.final !== undefined ||
    spec.movingState !== undefined ||
    spec.movingStep !== undefined ||
    spec.movingInverse !== undefined ||
    spec.movingInitial !== undefined ||
    spec.movingFinal !== undefined ||
    spec.orderedSet !== undefined ||
    spec.directArgs !== undefined ||
    spec.orderedSetFinal !== undefined ||
    spec.hypothetical !== undefined
  ) {
    throw fail(
      "is the whole aggregate; a registration naming it declares no step, initial state, final function or moving implementation",
    );
  }
  if (spec.cost !== undefined)
    throw fail("charges its own cost; an aggregate naming it declares none");
  const mismatch = (fact: string, kernel: string, declared: string): EngineError =>
    fail(`has ${fact} = ${kernel}; the registration declares ${fact} = ${declared}`);
  if (spec.volatility !== undefined && spec.volatility !== k.volatility) {
    throw mismatch("volatility", k.volatility, String(spec.volatility));
  }
  if (spec.strict !== undefined && spec.strict !== k.strict) {
    throw mismatch("strict", String(k.strict), String(spec.strict));
  }
  if (spec.keepsInputs !== undefined && spec.keepsInputs !== k.keepsInputs) {
    throw mismatch("keeps_inputs", String(k.keepsInputs), String(spec.keepsInputs));
  }
  if (spec.args.length !== k.args.length) {
    throw fail(`takes ${k.args.length} arguments, not ${spec.args.length}`);
  }
  // Each slot: a concrete type the kernel's slot admits, or the pseudo-type its slot names.
  for (let i = 0; i < spec.args.length; i++) {
    const n = spec.args[i]!;
    let sl: HostSlot;
    try {
      sl = parseHostSlot(types, n);
    } catch {
      throw engineError("undefined_object", `host aggregate ${name}: unknown argument type ${n}`);
    }
    if (!meetsKernelSlot(sl, k.args[i]!)) {
      throw fail(
        `does not accept ${slotName(sl)} as argument ${i + 1} (it takes ${describeSlot(k.args[i]!)})`,
      );
    }
  }
  let rsl: HostSlot;
  try {
    rsl = parseHostSlot(types, spec.result);
  } catch {
    throw engineError(
      "undefined_object",
      `host aggregate ${name}: unknown result type ${spec.result}`,
    );
  }
  if (concreteScalar(rsl) && sigIsHost(rsl.sig)) {
    // The engine's accumulator returns the class's carrier; binding it to a host type's own values
    // is not built (a kernel whose result slot names a class: bit_and).
    throw engineError(
      "feature_not_supported",
      `host aggregate ${name}: engine kernel ${k.name} cannot return host type ${slotName(rsl)}`,
    );
  }
  if (!meetsKernelSlot(rsl, k.result)) {
    throw fail(`does not return ${slotName(rsl)} (it returns ${describeSlot(k.result)})`);
  }
  // The types: concrete ones, or a polymorphic signature (the result read back from the call's
  // binding), as a callback aggregate's. The state rule is the result's: the kernel's state is the
  // engine's, so a call's binding (bindCall) reads it back without a transition type of its own.
  const s = sig(spec.result);
  if (s !== null) {
    const e = kernelEntry(spec, k, s.gen.argTypes, NO_SIG);
    e.gen = s.gen;
    e.genState = s.gen;
    return e;
  }
  const argTypes = spec.args.map((t) => sigType(types, t));
  return kernelEntry(spec, k, argTypes, sigType(types, spec.result));
}

// kernelEntry is the registered entry of an aggregate naming kernel k: no step, the kernel's facts and
// cost, and the kernel as a call binds it.
function kernelEntry(
  spec: HostAggregateSpec,
  k: EngineKernelRow,
  argTypes: HostSig[],
  result: HostSig,
): HostAggEntry {
  const e = new HostAggEntry(
    spec.name,
    argTypes,
    result,
    result,
    null,
    null,
    null,
    null,
    null,
    spec.orderDependent ?? false,
    BigInt(k.cost),
    spec.componentId ?? null,
  );
  e.stepStrict = k.strict;
  e.finalStrict = k.strict;
  e.volatility = k.volatility;
  e.keepsInputs = k.keepsInputs;
  e.ekernel = k;
  e.eagg = newAggregateKernel(k);
  return e;
}
