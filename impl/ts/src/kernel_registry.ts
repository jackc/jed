// The kernel registry (spec/design/builtin-registration.md D12 item 1, step D12a): an environment
// registers KERNELS — code with a contract and facts — under component-qualified names, and a
// database binds SQL signatures to them with CREATE FUNCTION … LANGUAGE internal AS 'kernel'
// (funcdef.ts). jed's engine kernels (kernels.toml, engine_kernel.ts) are the same catalog under
// the reserved component, named without a qualifier. A kernel is code, so it lives on the
// environment and is never written to a file; a definition records its name and version.
// Mirrors impl/go/kernel_registry.go.

import { engineError } from "./errors.ts";
import type { ResolvedType } from "./executor.ts";
import type { Type } from "./types.ts";
import { familyMatches, resolvedToScalar, resolvedTypeEqual } from "./executor.ts";
import { scalarLayout } from "./layout.ts";
import type { HostBatchKernel, HostKernel, Volatility } from "./extension.ts";
import type { HostLaneKernel } from "./host_lane.ts";
import type { HostPrepare } from "./host_prepare.ts";
import { DEFAULT_SRF_ROWS, type HostSetKernel } from "./host_srf.ts";
import { checkWindowKernel, type HostWindowKernel } from "./host_window.ts";
import {
  type HostSlot,
  type HostSlotKind,
  NO_SIG,
  parseHostResult,
  parseHostSlot,
  remapSlot,
  slotName,
  slotPolymorphic,
} from "./host_signature.ts";
import { slotType } from "./host_call_form.ts";
import type { HostTypeEntry } from "./host_type.ts";
import { LAYOUT_CLASSES, type LayoutClass } from "./layout_gen.ts";

// KernelField is one field of a composite shape (kernelComposite): its name and its type, spelled as
// a host function names a type.
export interface KernelField {
  name: string;
  type: string;
}

// KernelSlot is one slot of a kernel's contract: what an argument or the result of a SQL definition
// naming the kernel may be. Build one with kernelType, kernelClass, kernelEnum, kernelComposite or
// kernelDomain.
export type KernelSlot =
  | { readonly kind: "type"; readonly spelling: string }
  | { readonly kind: "class"; readonly class: string }
  | { readonly kind: "enum"; readonly labels: readonly string[] }
  | { readonly kind: "composite"; readonly fields: readonly KernelField[] }
  | { readonly kind: "domain"; readonly base: string };

// kernelType is a slot admitting the types spelling names, in the vocabulary of a host function's
// signature (registerFunction's argTypes): one type such as "text", "int8", "uuid", a host type's
// name or "int8[]"; a family "family:integer", admitting each member; a polymorphic pseudo-type
// "anyelement", "anyarray", "anycompatible", "anycompatiblearray", "anyrange" or "anyenum",
// admitting that pseudo-type or a type it could bind; or "any", admitting every type.
export function kernelType(spelling: string): KernelSlot {
  return { kind: "type", spelling };
}

// kernelClass is a slot admitting every type of the layout class named cls ("int64", "varbytes", …;
// layout-classes.md), built-in or host: the slot an engine kernel's contract uses.
export function kernelClass(cls: string): KernelSlot {
  return { kind: "class", class: cls };
}

// kernelEnum is a slot admitting an enum type whose labels are exactly labels, in this order: the
// shape a kernel that knows every label of a database's enum declares.
export function kernelEnum(...labels: string[]): KernelSlot {
  return { kind: "enum", labels: [...labels] };
}

// kernelComposite is a slot admitting a composite type whose fields are exactly fields, by name and
// type, in this order.
export function kernelComposite(...fields: KernelField[]): KernelSlot {
  return { kind: "composite", fields: fields.map((f) => ({ name: f.name, type: f.type })) };
}

// kernelDomain is a slot admitting a domain over the type base (spelled as kernelType spells one
// type).
export function kernelDomain(base: string): KernelSlot {
  return { kind: "domain", base };
}

// KernelSpec is host code a database may bind SQL functions to by name: CREATE FUNCTION f(…) RETURNS
// … LANGUAGE internal AS 'myapp.f'. Register one with EnvironmentBuilder.registerKernel.
//
// A kernel carries a contract — the types each argument and the result of a definition naming it may
// have — and its facts: volatility, strictness, whether it may raise an error, whether it preserves
// equality, and its cost. A definition's facts are its kernel's: CREATE FUNCTION may restate them
// (IMMUTABLE, STRICT, LEAKPROOF, COST n) but a restated fact that differs fails with SQLSTATE 22023.
// The defaults are a host function's: volatile, strict, cost 1, may raise, does not preserve
// equality, version 0.
export interface KernelSpec {
  // The kernel's name, component-qualified: "myapp.status_label".
  name: string;
  args: KernelSlot[];
  result: KernelSlot;
  // Exactly one of kernel (one row), batchKernel or laneKernel, as a host function's
  // (HostFunctionSpec). A function bound to the kernel receives its arguments as a host function's
  // kernel does, and reads the types its definition bound through its context
  // (HostContext.argType). A definition naming a lane kernel must bind types with a lane form
  // (22023 at CREATE FUNCTION otherwise).
  kernel?: HostKernel;
  batchKernel?: HostBatchKernel;
  laneKernel?: HostLaneKernel;
  // The facts, as a host function's (HostFunctionSpec): default volatile, strict, traps, no
  // preserved equality. SQL spells traps = false LEAKPROOF; preservesEquality has no SQL spelling.
  volatility?: Volatility;
  strict?: boolean;
  traps?: boolean;
  preservesEquality?: boolean;
  // As an aggregate's transition function (CREATE AGGREGATE … SFUNC naming a function bound to the
  // kernel), the state the kernel returns retains the row's arguments (default false): the aggregate
  // then charges each added row's arguments to query memory, as array_agg's retained inputs are. No
  // SQL spelling: a definition's facts are its kernel's (builtin-registration.md §3.4 item 3).
  keepsInputs?: boolean;
  // The cost charged per call (default 1n) and per byte of the arguments (default 0n); a negative
  // one fails registration with 22023.
  cost?: bigint;
  sizeCost?: bigint;
  // A prepare hook, as HostFunctionSpec.prepare.
  prepare?: HostPrepare;
  // A SET-RETURNING kernel's code (host_srf.ts), in place of kernel, batchKernel or laneKernel, as
  // HostFunctionSpec.setKernel is for a host function. Its result is what a definition naming it
  // returns a set of — kernelType(t) for RETURNS SETOF t, kernelComposite(fields…) for RETURNS
  // TABLE(…) with exactly those column names and types, or kernelType("record") for RETURNS SETOF
  // record. Its cost is charged per row.
  setKernel?: HostSetKernel;
  // A set-returning kernel's row estimate, PostgreSQL's ROWS (default 1000n): a definition naming
  // the kernel takes it, and may restate it. It must be positive, and only a set kernel declares it
  // (SQLSTATE 22023 at registration).
  rows?: bigint;
  // A WINDOW kernel's code (host_window.ts), in place of the other kernels, as
  // HostFunctionSpec.windowKernel is for a host function: CREATE FUNCTION f(…) RETURNS t WINDOW
  // LANGUAGE internal AS 'name' binds it, and a definition without WINDOW does not (SQLSTATE 22023),
  // nor does WINDOW bind any other kernel.
  windowKernel?: HostWindowKernel;
  // Whether a window kernel's value depends on the current row's frame (default false), as
  // HostFunctionSpec.frameSensitive. It has no SQL spelling: a definition's facts are its kernel's.
  frameSensitive?: boolean;
  // The kernel's semantic version (default 0, an unsigned 32-bit integer). A function definition
  // records the version of the kernel it names; a database opened where the kernel is registered at
  // another version cannot call the function (SQLSTATE XX002) until it is re-created.
  version?: number;
}

// KernelShapeField is one field of a composite shape, its type resolved.
export type KernelShapeField = { name: string; slot: HostSlot };

// KernelContractSlot is a KernelSlot resolved at registration.
export type KernelContractSlot = {
  kind: KernelSlot["kind"];
  // "type"; "domain": the base type.
  slot: HostSlot;
  cls: LayoutClass | null;
  labels: readonly string[];
  fields: readonly KernelShapeField[];
};

// KernelEntry is a registered kernel (registerKernel).
export type KernelEntry = {
  readonly name: string;
  readonly component: string;
  readonly version: number;
  readonly args: readonly KernelContractSlot[];
  readonly result: KernelContractSlot;
  // The facts and the code, as a host function's (HostFuncEntry).
  readonly volatility: Volatility;
  readonly strict: boolean;
  readonly traps: boolean;
  readonly preservesEquality: boolean;
  readonly keepsInputs: boolean;
  readonly cost: bigint;
  readonly perByte: bigint;
  readonly kernel: HostKernel | null;
  readonly batchKernel: HostBatchKernel | null;
  readonly laneKernel: HostLaneKernel | null;
  readonly prepare: HostPrepare | null;
  // setKernel, rows and setRecord are a set-returning kernel's (host_srf.ts): its row producer, its
  // row estimate, and whether it returns SETOF record (result is then a placeholder).
  readonly setKernel: HostSetKernel | null;
  readonly rows: bigint;
  readonly setRecord: boolean;
  // windowKernel and frameSensitive are a window kernel's (host_window.ts).
  readonly windowKernel: HostWindowKernel | null;
  readonly frameSensitive: boolean;
};

// noneSlot is the placeholder slot of a shape contract (one singleton, compared by identity), made on
// first use: NO_SIG is not yet initialized while the module graph's import cycle loads this module.
let NONE_SLOT: HostSlot | null = null;
function noneSlot(): HostSlot {
  NONE_SLOT ??= { kind: "exact", sig: NO_SIG, ctype: null, family: "" };
  return NONE_SLOT;
}

// kernelComponent is a kernel name's component: "myapp.status_label" is component "myapp". An
// unqualified name is the reserved component's (jed's engine kernels).
export function kernelComponent(name: string): string {
  const i = name.lastIndexOf(".");
  return i >= 0 ? name.slice(0, i) : "";
}

// newKernelEntry validates and resolves a kernel registration against the builder's host types
// (registerKernel). 22023 for a name that is not component-qualified (a non-empty component, a dot,
// a non-empty local name: unqualified names are jed's engine kernels), a negative cost, a version
// that is not an unsigned 32-bit integer, or not exactly one callback; 42710 when a kernel of the
// name is already registered; 42704 for an unknown type, family or layout class in its contract;
// and 42P13 for a polymorphic result with no polymorphic argument.
export function newKernelEntry(
  existing: readonly KernelEntry[],
  types: readonly HostTypeEntry[],
  k: KernelSpec,
): KernelEntry {
  const fail = (msg: string) => engineError("invalid_parameter_value", `kernel ${k.name}: ${msg}`);
  const i = k.name.lastIndexOf(".");
  if (i <= 0 || i === k.name.length - 1) {
    throw fail("a host kernel's name is component-qualified (component.name)");
  }
  const cost = k.cost ?? 1n;
  const perByte = k.sizeCost ?? 0n;
  if (cost < 0n || perByte < 0n) throw fail("cost must be non-negative");
  const n =
    (k.kernel !== undefined ? 1 : 0) +
    (k.batchKernel !== undefined ? 1 : 0) +
    (k.laneKernel !== undefined ? 1 : 0) +
    (k.setKernel !== undefined ? 1 : 0) +
    (k.windowKernel !== undefined ? 1 : 0);
  if (n === 0) throw fail("no kernel");
  if (n > 1) {
    throw fail(
      "exactly one of kernel, batchKernel, laneKernel, setKernel or windowKernel must be given",
    );
  }
  checkWindowKernel(k);
  if (k.setKernel === undefined && k.rows !== undefined) {
    throw fail("ROWS is not applicable when kernel does not return a set");
  }
  const rows = k.rows ?? DEFAULT_SRF_ROWS;
  if (k.setKernel !== undefined && rows < 1n) throw fail("ROWS must be positive");
  const version = k.version ?? 0;
  if (!Number.isInteger(version) || version < 0 || version > 0xffffffff) {
    throw fail("version must be an unsigned 32-bit integer");
  }
  for (const e of existing) {
    if (e.name === k.name) {
      throw engineError("duplicate_object", `kernel ${k.name} already registered`);
    }
  }
  const args: KernelContractSlot[] = [];
  const slots: HostSlot[] = [];
  for (const s of k.args) {
    const cs = resolveKernelSlot(types, k.name, s);
    args.push(cs);
    if (cs.kind === "type") slots.push(cs.slot);
  }
  const entry = (result: KernelContractSlot, setRecord: boolean): KernelEntry => ({
    name: k.name,
    component: k.name.slice(0, i),
    version,
    args,
    result,
    volatility: k.volatility ?? "volatile",
    strict: k.strict ?? true,
    traps: k.traps ?? true,
    preservesEquality: k.preservesEquality ?? false,
    keepsInputs: k.keepsInputs ?? false,
    cost,
    perByte,
    kernel: k.kernel ?? null,
    batchKernel: k.batchKernel ?? null,
    laneKernel: k.laneKernel ?? null,
    prepare: k.prepare ?? null,
    setKernel: k.setKernel ?? null,
    rows,
    setRecord,
    windowKernel: k.windowKernel ?? null,
    frameSensitive: k.frameSensitive ?? false,
  });
  if (k.result.kind === "type" && k.result.spelling === "record") {
    if (k.setKernel === undefined) {
      throw engineError(
        "invalid_function_definition",
        `kernel ${k.name}: only a set-returning kernel returns record`,
      );
    }
    // SETOF record: a call's column-definition list gives the row (host_srf.ts).
    return entry({ kind: "type", slot: noneSlot(), cls: null, labels: [], fields: [] }, true);
  }
  const result = resolveKernelSlot(types, k.name, k.result);
  if (result.kind === "type" && result.slot.kind === "any") {
    throw engineError(
      "invalid_function_definition",
      `kernel ${k.name}: "any" is not a result type`,
    );
  }
  if (result.kind === "type" && slotPolymorphic(result.slot)) {
    // A polymorphic result reads its type from a polymorphic argument, as PostgreSQL requires.
    parseHostResult(types, k.name, slotName(result.slot), slots);
  }
  return entry(result, false);
}

// resolveKernelSlot resolves one contract slot's type names against the builder (42704 unknown).
function resolveKernelSlot(
  types: readonly HostTypeEntry[],
  kernel: string,
  s: KernelSlot,
): KernelContractSlot {
  const unknown = (what: string) =>
    engineError("undefined_object", `kernel ${kernel}: unknown ${what}`);
  const out: KernelContractSlot = {
    kind: s.kind,
    slot: noneSlot(),
    cls: null,
    labels: [],
    fields: [],
  };
  switch (s.kind) {
    case "type":
    case "domain": {
      const spelling = s.kind === "type" ? s.spelling : s.base;
      let sl: HostSlot;
      try {
        sl = parseHostSlot(types, spelling);
      } catch {
        throw unknown(`type ${spelling}`);
      }
      if (s.kind === "domain" && sl.kind !== "exact") {
        throw engineError(
          "invalid_parameter_value",
          `kernel ${kernel}: a domain's base is one type`,
        );
      }
      out.slot = sl;
      break;
    }
    case "class": {
      const c = LAYOUT_CLASSES.find((info) => info.name === s.class);
      if (c === undefined) throw unknown(`layout class ${s.class}`);
      out.cls = c.name;
      break;
    }
    case "enum":
      s.labels.forEach((l, j) => {
        if (s.labels.slice(0, j).includes(l)) {
          throw engineError(
            "invalid_parameter_value",
            `kernel ${kernel}: enum label ${JSON.stringify(l)} is listed twice`,
          );
        }
      });
      out.labels = [...s.labels];
      break;
    case "composite": {
      const fields: KernelShapeField[] = [];
      for (const f of s.fields) {
        let sl: HostSlot | null = null;
        try {
          sl = parseHostSlot(types, f.type);
        } catch {
          sl = null;
        }
        if (sl === null || sl.kind !== "exact") throw unknown(`type ${f.type}`);
        fields.push({ name: f.name, slot: sl });
      }
      out.fields = fields;
      break;
    }
  }
  return out;
}

// remapKernel is a kernel entry with its host types re-pointed through remap (freezeHosts).
export function remapKernel(k: KernelEntry, remap: Map<HostTypeEntry, HostTypeEntry>): KernelEntry {
  if (remap.size === 0) return k;
  const one = (c: KernelContractSlot): KernelContractSlot => ({
    ...c,
    slot: c.slot === noneSlot() ? c.slot : remapSlot(c.slot, remap),
    fields: c.fields.map((f) => ({ name: f.name, slot: remapSlot(f.slot, remap) })),
  });
  return { ...k, args: k.args.map(one), result: one(k.result) };
}

// FuncBoundType is one type of a definition's signature, resolved against the database (funcdef.ts).
export type FuncBoundType = {
  // text is the stored spelling (FuncParam.type).
  text: string;
  // pseudo marks a polymorphic pseudo-type or "any", poly its slot kind.
  pseudo: boolean;
  poly: HostSlotKind | null;
  // rt is a concrete type (a domain's erased base); { kind: "null" } for a pseudo-type.
  rt: ResolvedType;
  // domain is the domain the type names (or, with domainArray, the element domain of the array it
  // names), or "".
  domain: string;
  domainArray: boolean;
  // table is the table whose row type the type names (D12 item 1), or "".
  table: string;
  // dt is the concrete type's declaration (a domain's base), for reading a value of it from text
  // (builtin-registration.md D12b); absent for a pseudo-type.
  dt?: Type;
  // set marks a set-returning definition's result (host_srf.ts): of the type above (SETOF t), of
  // record (SETOF record; record), or of the named columns (RETURNS TABLE; columns, colNames).
  set?: boolean;
  record?: boolean;
  columns?: FuncBoundType[];
  colNames?: string[];
};

// describeContractSlot is the slot's contract for a message.
export function describeContractSlot(c: KernelContractSlot): string {
  switch (c.kind) {
    case "class":
      return `a type of class ${c.cls}`;
    case "enum":
      return `an enum with labels (${c.labels.join(", ")})`;
    case "composite":
      return `a composite type (${c.fields.map((f) => `${f.name} ${slotName(f.slot)}`).join(", ")})`;
    case "domain":
      return `a domain over ${slotName(c.slot)}`;
    default:
      return slotName(c.slot);
  }
}

// boundClass is the layout class of a concrete scalar or host type, or null.
export function boundClass(t: FuncBoundType): LayoutClass | null {
  if (t.pseudo) return null;
  if (t.rt.kind === "host") return t.rt.t.cls;
  const st = resolvedToScalar(t.rt);
  return st === null ? null : (scalarLayout(st)?.class ?? null);
}

// contractAdmits reports whether a definition's bound type t meets the slot (builtin-registration.md
// D12 item 2): a domain meets a slot its base meets, unless the slot is a domain shape.
export function contractAdmits(c: KernelContractSlot, t: FuncBoundType): boolean {
  switch (c.kind) {
    case "type":
      return slotAdmitsBound(c.slot, t);
    case "class": {
      const cl = boundClass(t);
      return cl !== null && cl === c.cls;
    }
    case "enum": {
      if (t.pseudo || t.rt.kind !== "enum" || t.rt.t.labels.length !== c.labels.length)
        return false;
      return t.rt.t.labels.every((l, i) => l.label === c.labels[i]);
    }
    case "composite": {
      if (
        t.pseudo ||
        t.rt.kind !== "composite" ||
        (t.rt.name === null && t.table === "") ||
        t.rt.fields.length !== c.fields.length
      ) {
        return false;
      }
      return t.rt.fields.every(
        (f, i) =>
          f.name === c.fields[i]!.name && resolvedTypeEqual(f.type, slotType(c.fields[i]!.slot)),
      );
    }
    case "domain":
      return (
        t.domain !== "" && !t.domainArray && !t.pseudo && resolvedTypeEqual(t.rt, slotType(c.slot))
      );
  }
}

// slotAdmitsBound reports whether a contract type slot admits a definition's type: an exact slot the
// same type; a family slot a member; a polymorphic slot the same pseudo-type or a concrete type it
// could bind; "any" every type.
function slotAdmitsBound(sl: HostSlot, t: FuncBoundType): boolean {
  if (sl.kind === "any") return true;
  if (t.pseudo) return sl.kind === t.poly;
  switch (sl.kind) {
    case "exact":
      return resolvedTypeEqual(t.rt, slotType(sl));
    case "family":
      return familyMatches(sl.family, t.rt);
    case "anyelement":
    case "anycompatible":
      return true;
    case "anyarray":
    case "anycompatiblearray":
      return t.rt.kind === "array";
    case "anyrange":
      return t.rt.kind === "range";
    case "anyenum":
      return t.rt.kind === "enum";
  }
}
