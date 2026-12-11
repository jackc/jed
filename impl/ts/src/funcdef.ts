// Function definitions (spec/design/builtin-registration.md D12, step D12a): CREATE FUNCTION …
// LANGUAGE internal AS 'kernel' binds a SQL signature in a database to a kernel of the environment
// (kernel_registry.ts). A definition is a catalog object written to the file (format.md *Function
// entry*); its kernel is code and is not. A database's view of the host registry is the
// environment's preloaded functions followed by its definitions, bound to their kernels
// (funcRegistry): the preloaded tier resolves first, and a definition changes how a call resolves
// only by a strictly cheaper match (D1, D12 item 4). Mirrors impl/go/funcdef.go.

import type { DefaultDef, Expr } from "./ast.ts";
import type { Table } from "./catalog.ts";
import { type EngineError, engineError } from "./errors.ts";
import type { Environment } from "./environment.ts";
import type { ResolvedType, RExpr } from "./executor.ts";
import { estimatorExpressionChildren, resolvedTypeEqual } from "./executor.ts";
import {
  type HostBatchKernel,
  HostFuncEntry,
  type HostFunctions,
  type HostFunctionSpec,
  type HostKernel,
} from "./extension.ts";
import {
  describeSlot,
  type EngineKernelFacts,
  type EngineKernelRow,
  engineKernelNamed,
  kregOf,
  slotAdmits,
} from "./engine_kernel.ts";
import type { FuncKind } from "./host_aggregate.ts";
import { resolveCallNotation, slotType } from "./host_call_form.ts";
import { type HostLaneKernel, resolveLaneForms } from "./host_lane.ts";
import { DEFAULT_SRF_ROWS, type HostSetForm, type HostSetInfo, noResultRule } from "./host_srf.ts";
import type { HostWindowInfo } from "./host_window.ts";
import { sigOfResolved } from "./host_resolve.ts";
import {
  concreteScalar,
  type HostResultRule,
  type HostSlot,
  NO_SIG,
  parseHostResult,
  polymorphicSlotKind,
  slotName,
} from "./host_signature.ts";
import { builtinTypeNamed, type HostSig, preloadedNamed } from "./host_type.ts";
import {
  contractAdmits,
  describeContractSlot,
  type FuncBoundType,
  type KernelEntry,
  kernelComponent,
} from "./kernel_registry.ts";
import { bindDefinitions } from "./opdef.ts";
import { rangeByName } from "./range.ts";
import { resolve } from "./resolve.ts";
import { ParamTypes, resolvedTypeOf, resolvedTypeOfCol, rtName, Scope } from "./scope.ts";
import type { Snapshot } from "./snapshot.ts";
import {
  arrayT,
  hostTypmodOf,
  rangeT,
  recordT,
  scalarT,
  scalarTypeFromName,
  type Type,
} from "./types.ts";
import { nullValue } from "./value.ts";

export type { FuncBoundType } from "./kernel_registry.ts";

// FuncParam is one parameter of a function definition.
export type FuncParam = {
  // name is the parameter's name ("" for none).
  name: string;
  // type is the parameter's type as the definition stores it: jed's canonical spelling of a
  // built-in type (i64, text[], i32range), a database type's name (an enum, composite or domain),
  // or a pseudo-type (anyelement, any). A type modifier is not part of a signature.
  type: string;
  variadic: boolean;
  // default is the DEFAULT expression (null: none): its text persists, and it is evaluated where a
  // call omits the argument.
  default: DefaultDef | null;
};

// FuncDef is a function definition (the catalog object). Never mutated in place.
export type FuncDef = {
  name: string;
  params: FuncParam[];
  // result is the result type's stored spelling: the type, or the type a set is of (SETOF t,
  // "record" for SETOF record); "" for RETURNS TABLE, whose columns hold the row.
  result: string;
  // set marks a set-returning definition (RETURNS SETOF t or TABLE(…), host_srf.ts); columns are a
  // RETURNS TABLE definition's columns, each a name and a type's stored spelling (null otherwise).
  set: boolean;
  columns: FuncParam[] | null;
  // window marks a window function (CREATE FUNCTION … WINDOW, host_window.ts), bound to a window
  // kernel.
  window: boolean;
  // kernel is the kernel's name: "int64_add" for one of jed's, "myapp.status_label" for a host's.
  kernel: string;
  // version is the kernel's version when the definition was created (D5): a host kernel registered
  // at another version leaves the function uncallable.
  version: number;
};

// funcDefKey is the catalog key of a definition of name over types: name(identity).
export function funcDefKey(name: string, types: readonly string[]): string {
  return `${name}(${types.join(",")})`;
}

// funcKey is the definition's catalog key: its name and its argument types (PostgreSQL's identity
// arguments), comma-separated.
export function funcKey(d: FuncDef): string {
  return funcDefKey(
    d.name,
    d.params.map((p) => p.type),
  );
}

// funcDisplay is the definition as messages name it: name(type, type).
export function funcDisplay(d: FuncDef): string {
  return `${d.name}(${d.params.map((p) => p.type).join(", ")})`;
}

// funcArguments is the parameter list as CREATE FUNCTION writes it: [VARIADIC] [name] type
// [DEFAULT expr], comma-separated.
export function funcArguments(d: FuncDef): string {
  return d.params
    .map((p) => {
      let s = p.variadic ? "VARIADIC " : "";
      if (p.name !== "") s += `${p.name} `;
      s += p.type;
      if (p.default !== null) s += ` DEFAULT ${p.default.text}`;
      return s;
    })
    .join(", ");
}

// funcReturns is the result as CREATE FUNCTION writes it after RETURNS: the type, SETOF the type,
// or TABLE(name type, …).
export function funcReturns(d: FuncDef): string {
  if (d.columns !== null) return `TABLE(${d.columns.map((c) => `${c.name} ${c.type}`).join(", ")})`;
  if (d.set) return `SETOF ${d.result}`;
  return d.result;
}

// funcReturnType is PostgreSQL's prorettype of the definition, which OR REPLACE keeps: the result
// type (the type a set is of), a one-column TABLE's column type, or "record" for a wider TABLE.
export function funcReturnType(d: FuncDef): string {
  if (d.columns !== null) return d.columns.length === 1 ? d.columns[0]!.type : "record";
  return d.result;
}

// funcDefKind is the definition's kind (D10): set-returning, a window function, or scalar.
export function funcDefKind(d: FuncDef): FuncKind {
  if (d.set) return "setReturning";
  if (d.window) return "window";
  return "scalar";
}

// funcCreateStatement is a CREATE FUNCTION statement that recreates the definition (jed_functions'
// definition column, introspection.md §5.6).
export function funcCreateStatement(d: FuncDef): string {
  return (
    `CREATE FUNCTION ${d.name}(${funcArguments(d)}) RETURNS ${funcReturns(d)}` +
    ` LANGUAGE internal${d.window ? " WINDOW" : ""} AS '${d.kernel.replaceAll("'", "''")}'`
  );
}

// cutArraySuffix splits a trailing "[]" off a type spelling.
export function cutArraySuffix(s: string): [string, boolean] {
  return s.length >= 2 && s.endsWith("[]") ? [s.slice(0, -2), true] : [s, false];
}

// functionsNamed is the definitions of name, in key order.
export function functionsNamed(snap: Snapshot, name: string): FuncDef[] {
  return snap.functionsSorted().filter((d) => d.name === name);
}

// functionsNamingType are the definitions whose signature names type name (or an array of it).
export function functionsNamingType(snap: Snapshot, name: string): FuncDef[] {
  const names = (t: string): boolean => cutArraySuffix(t)[0] === name;
  return snap
    .functionsSorted()
    .filter(
      (d) =>
        names(d.result) ||
        d.params.some((p) => names(p.type)) ||
        (d.columns ?? []).some((c) => names(c.type)),
    );
}

// tableRowTypeFunctions is the definitions naming table name's row type: those naming the name,
// when no type or domain of the name shadows the table (funcTypeSpelling's order).
export function tableRowTypeFunctions(snap: Snapshot, name: string): FuncDef[] {
  if (snap.table(name) === undefined || snap.domains.has(name)) return [];
  if (snap.userType(name) !== null) return [];
  return functionsNamingType(snap, name);
}

// ---- types --------------------------------------------------------------------------------------

// funcTypeSpelling is the stored spelling of a declared type: the canonical name of a built-in type,
// a database type's own name, or a pseudo-type's; arrays take one [] whatever their declared
// dimensions, as PostgreSQL's do. A modifier is dropped, as PostgreSQL drops it from a signature. An
// unknown name is 42704.
export function funcTypeSpelling(snap: Snapshot, name: string, array: boolean): string {
  for (;;) {
    const [b, ok] = cutArraySuffix(name);
    if (!ok) break;
    name = b;
    array = true;
  }
  if (polymorphicSlotKind(name) !== null) {
    if (array) throw engineError("undefined_object", `type ${name}[] does not exist`);
    return name;
  }
  const suffix = array ? "[]" : "";
  if (snap.domains.has(name)) return name + suffix;
  const st = scalarTypeFromName(name);
  if (st !== undefined) return rtName(resolvedTypeOf(st)) + suffix;
  const be = preloadedNamed(name);
  if (be !== null) return be.name + suffix;
  if (rangeByName(name) !== undefined) return name + suffix;
  if (snap.userType(name) !== null) return name + suffix;
  if (snap.table(name) !== undefined) {
    // A table's row type (D12 item 1), a composite of the table's columns.
    if (array) {
      throw engineError(
        "feature_not_supported",
        `an array of table ${name}'s row type in a function signature is not supported`,
      );
    }
    return name;
  }
  throw engineError("undefined_object", `type ${name} does not exist`);
}

// tableRowType is the row type of table t: an anonymous record of its columns, by name and type, as
// a whole-row reference of t is typed (composite.md §10.4).
function tableRowType(t: Table): Type {
  return recordT(t.columns.map((c) => ({ name: c.name, ty: c.type })));
}

// funcType resolves a stored spelling against the database (42704 for a type that no longer
// exists).
export function funcType(snap: Snapshot, text: string): FuncBoundType {
  const out: FuncBoundType = {
    text,
    pseudo: false,
    poly: null,
    rt: { kind: "null" },
    domain: "",
    domainArray: false,
    table: "",
  };
  const k = polymorphicSlotKind(text);
  if (k !== null) {
    out.pseudo = true;
    out.poly = k;
    return out;
  }
  const [base, array] = cutArraySuffix(text);
  let dt: Type;
  const d = snap.domains.get(base);
  const bt = builtinTypeNamed(base);
  const r = rangeByName(base);
  const ut = snap.userType(base);
  const t = snap.table(base);
  if (d !== undefined) {
    out.domain = base;
    out.domainArray = array;
    dt = d.type;
  } else if (bt !== undefined) {
    dt = bt;
  } else if (r !== undefined) {
    dt = rangeT(scalarT(scalarTypeFromName(r.element)!));
  } else if (ut !== null) {
    dt = ut;
  } else if (t !== undefined && !array) {
    out.table = base;
    dt = tableRowType(t);
  } else {
    throw engineError("undefined_object", `type ${base} does not exist`);
  }
  if (array) dt = arrayT(dt);
  out.dt = dt;
  out.rt = resolvedTypeOfCol(dt, snap);
  return out;
}

// boundSlot is a bound type as a host signature slot: a pseudo-type's slot, one scalar or host
// type, or a container or database type (exact, matched by resolvedTypeEqual).
export function boundSlot(t: FuncBoundType): HostSlot {
  if (t.pseudo) return { kind: t.poly!, sig: NO_SIG, ctype: null, family: "" };
  const sig = sigOfResolved(t.rt);
  if (sig !== null) return { kind: "exact", sig, ctype: null, family: "" };
  return { kind: "exact", sig: NO_SIG, ctype: t.rt, family: "" };
}

// boundSlots is the bound types as host signature slots.
export function boundSlots(args: readonly FuncBoundType[]): HostSlot[] {
  return args.map(boundSlot);
}

// boundSignature resolves a definition's types: its arguments' and its result's (42704).
export function boundSignature(
  snap: Snapshot,
  d: FuncDef,
): { args: FuncBoundType[]; result: FuncBoundType } {
  const args = d.params.map((p) => funcType(snap, p.type));
  if (d.columns !== null) {
    const columns = d.columns.map((c) => funcType(snap, c.type));
    const result: FuncBoundType = {
      text: "",
      pseudo: false,
      poly: null,
      rt: { kind: "null" },
      domain: "",
      domainArray: false,
      table: "",
      set: true,
      columns,
      colNames: d.columns.map((c) => c.name),
    };
    return { args, result };
  }
  if (d.set && d.result === "record") {
    const result: FuncBoundType = {
      text: "record",
      pseudo: false,
      poly: null,
      rt: { kind: "null" },
      domain: "",
      domainArray: false,
      table: "",
      set: true,
      record: true,
    };
    return { args, result };
  }
  const result = funcType(snap, d.result);
  result.set = d.set;
  return { args, result };
}

// boundSetForm is a set-returning result's output shape.
export function boundSetForm(t: FuncBoundType): HostSetForm {
  if (t.columns !== undefined) return "table";
  if (t.record === true) return "record";
  return "of";
}

// boundRow is a RETURNS TABLE result's columns as an anonymous composite.
export function boundRow(t: FuncBoundType): ResolvedType {
  return {
    kind: "composite",
    name: null,
    fields: t.columns!.map((c, i) => ({ name: t.colNames![i]!, type: c.rt })),
  };
}

// ---- binding a definition to its kernel ---------------------------------------------------------

// FuncKernel is the kernel a definition names: one of jed's engine kernels or a registered host
// kernel. Both null when the environment has none of the name.
export type FuncKernel = { engine: EngineKernelRow | null; host: KernelEntry | null };

// lookupKernel finds kernel name: an unqualified name is jed's (kernels.toml, a kernel offered to a
// registration), a qualified one a host's (registerKernel).
export function lookupKernel(reg: HostFunctions | null, name: string): FuncKernel {
  if (kernelComponent(name) === "") {
    // An aggregate kernel is no function's (PostgreSQL has no internal function of an aggregate's
    // name): a definition naming one finds no function.
    const k = engineKernelNamed(name);
    return { engine: k?.host && k.aggregate !== true ? k : null, host: null };
  }
  return { engine: null, host: reg?.kernel(name) ?? null };
}

// kernelVersion is the kernel's version (an engine kernel's is 0).
export function kernelVersion(k: FuncKernel): number {
  return k.host !== null ? k.host.version : 0;
}

// KernelFacts are a kernel's facts.
export type KernelFacts = {
  volatility: "immutable" | "stable" | "volatile";
  strict: boolean;
  traps: boolean;
  preserves: boolean;
  cost: bigint;
};

// kernelFacts are the kernel's facts.
export function kernelFacts(k: FuncKernel): KernelFacts {
  if (k.engine !== null) {
    const e = k.engine;
    return {
      volatility: e.volatility,
      strict: e.strict,
      traps: e.traps,
      preserves: e.preservesEquality,
      cost: BigInt(e.cost),
    };
  }
  const h = k.host!;
  return {
    volatility: h.volatility,
    strict: h.strict,
    traps: h.traps,
    preserves: h.preservesEquality,
    cost: h.cost,
  };
}

// checkContract checks a definition's bound types against the kernel's contract: the 22023 it
// fails with, or null. window is the definition's WINDOW.
export function checkContract(
  k: FuncKernel,
  name: string,
  args: readonly FuncBoundType[],
  result: FuncBoundType,
  window: boolean,
): EngineError | null {
  const kname = k.engine !== null ? k.engine.name : k.host!.name;
  const fail = (msg: string): EngineError =>
    engineError("invalid_parameter_value", `function ${name}: kernel ${kname} ${msg}`);
  // A set-returning definition binds a set-returning kernel, and only it (host_srf.ts).
  const kset = k.host !== null && k.host.setKernel !== null;
  if ((result.set === true) !== kset) {
    return fail(
      kset
        ? "returns a set: the definition is RETURNS SETOF or RETURNS TABLE"
        : "does not return a set",
    );
  }
  // A window definition binds a window kernel, and only it (host_window.ts).
  const kwin = k.host !== null && k.host.windowKernel !== null;
  if (window !== kwin) {
    return fail(kwin ? "is a window kernel: the definition is WINDOW" : "is not a window kernel");
  }
  if (k.engine !== null) {
    const e = k.engine;
    if (args.length !== e.args.length) {
      return fail(`takes ${e.args.length} arguments, not ${args.length}`);
    }
    const sigOf = (t: FuncBoundType): HostSig | null => (t.pseudo ? null : sigOfResolved(t.rt));
    for (let i = 0; i < args.length; i++) {
      const sig = sigOf(args[i]!);
      if (sig === null || !slotAdmits(e.args[i]!, sig)) {
        return fail(
          `does not accept ${args[i]!.text} as argument ${i + 1} (it takes ${describeSlot(e.args[i]!)})`,
        );
      }
    }
    const sig = sigOf(result);
    if (sig === null || !slotAdmits(e.result, sig)) {
      return fail(`does not return ${result.text} (it returns ${describeSlot(e.result)})`);
    }
    return null;
  }
  const h = k.host!;
  if (args.length !== h.args.length) {
    return fail(`takes ${h.args.length} arguments, not ${args.length}`);
  }
  for (let i = 0; i < args.length; i++) {
    if (!contractAdmits(h.args[i]!, args[i]!)) {
      return fail(
        `does not accept ${args[i]!.text} as argument ${i + 1} (it takes ${describeContractSlot(h.args[i]!)})`,
      );
    }
  }
  if (result.set === true) return checkSetResult(h, result, fail);
  if (!contractAdmits(h.result, result)) {
    return fail(`does not return ${result.text} (it returns ${describeContractSlot(h.result)})`);
  }
  return null;
}

// checkSetResult checks a set-returning definition's output against its kernel's: SETOF t a type
// the kernel's result admits, SETOF record a record kernel, TABLE(…) a composite kernel result with
// exactly those column names and types.
function checkSetResult(
  h: KernelEntry,
  result: FuncBoundType,
  fail: (msg: string) => EngineError,
): EngineError | null {
  const kernelSays = (): string => {
    if (h.setRecord) return "SETOF record";
    if (h.result.kind === "composite") {
      return `TABLE(${h.result.fields.map((f) => `${f.name} ${slotName(f.slot)}`).join(", ")})`;
    }
    return `SETOF ${describeContractSlot(h.result)}`;
  };
  switch (boundSetForm(result)) {
    case "record":
      if (h.setRecord) return null;
      return fail(`does not return SETOF record (it returns ${kernelSays()})`);
    case "table": {
      const cols = result.columns!;
      let ok =
        !h.setRecord && h.result.kind === "composite" && h.result.fields.length === cols.length;
      for (let i = 0; ok && i < cols.length; i++) {
        const c = cols[i]!;
        ok =
          !c.pseudo &&
          h.result.fields[i]!.name === result.colNames![i] &&
          resolvedTypeEqual(c.rt, slotType(h.result.fields[i]!.slot));
      }
      if (!ok) {
        const parts = cols.map((c, i) => `${result.colNames![i]} ${c.text}`);
        return fail(`does not return TABLE(${parts.join(", ")}) (it returns ${kernelSays()})`);
      }
      return null;
    }
  }
  if (h.setRecord || h.result.kind === "composite" || !contractAdmits(h.result, result)) {
    return fail(`does not return SETOF ${result.text} (it returns ${kernelSays()})`);
  }
  return null;
}

// funcEntryOf builds the host registry entry of definition d over its bound types and kernel k
// (an unavailable kernel when reason is non-null). It throws (42P13, 22023) for a signature the
// registry's call machinery cannot take, which CREATE FUNCTION reports.
export function funcEntryOf(
  reg: HostFunctions | null,
  d: FuncDef,
  args: readonly FuncBoundType[],
  result: FuncBoundType,
  k: FuncKernel,
  reason: string | null,
): HostFuncEntry {
  const types = reg?.types ?? [];
  const slots = boundSlots(args);
  let generic = slots.some((sl) => !concreteScalar(sl));
  const setForm = result.set === true ? boundSetForm(result) : null;
  const rule: HostResultRule =
    setForm !== null && setForm !== "of"
      ? noResultRule() // No one result type (host_srf.ts).
      : result.pseudo
        ? parseHostResult(types, d.name, result.text, slots)
        : { kind: "fixed", fixed: boundSlot(result) };
  generic ||= rule.kind !== "fixed" || !concreteScalar(rule.fixed);
  const argTypes = slots.map((sl) => (concreteScalar(sl) ? sl.sig : NO_SIG));
  const res = rule.kind === "fixed" && concreteScalar(rule.fixed) ? rule.fixed.sig : NO_SIG;
  const spec: HostFunctionSpec = { name: d.name, argTypes: [], result: "" };
  let kernel: HostKernel | null = null;
  let batchKernel: HostBatchKernel | null = null;
  let laneKernel: HostLaneKernel | null = null;
  let laneForms: ReturnType<typeof resolveLaneForms> | null = null;
  let kfacts: EngineKernelFacts | null = null;
  let cost = 1n;
  const set: HostSetInfo | null =
    setForm === null
      ? null
      : {
          kernel: () => null,
          form: setForm,
          rows: DEFAULT_SRF_ROWS,
          row: setForm === "table" ? boundRow(result) : null,
        };
  const window: HostWindowInfo | null = d.window
    ? { kernel: () => nullValue(), frameSensitive: false }
    : null;
  if (reason !== null) {
    spec.volatility = "volatile";
    spec.traps = true;
    spec.strict = false;
    const msg = `function ${funcDisplay(d)} cannot be called: ${reason}`;
    kernel = () => {
      throw engineError("collation_version_mismatch", msg);
    };
    if (set !== null) {
      kernel = null;
      set.kernel = () => {
        throw engineError("collation_version_mismatch", msg);
      };
    }
    if (window !== null) {
      kernel = null;
      window.kernel = () => {
        throw engineError("collation_version_mismatch", msg);
      };
    }
  } else if (k.engine !== null) {
    if (generic) {
      throw engineError(
        "invalid_parameter_value",
        `function ${d.name}: an engine kernel takes concrete scalar argument and result types`,
      );
    }
    const f = kernelFacts(k);
    kfacts = {
      kernel: k.engine,
      volatility: f.volatility,
      traps: f.traps,
      preservesEquality: f.preserves,
      strict: f.strict,
      keepsInputs: k.engine.keepsInputs,
    };
    cost = f.cost;
  } else {
    const h = k.host!;
    spec.volatility = h.volatility;
    spec.strict = h.strict;
    spec.traps = h.traps;
    spec.preservesEquality = h.preservesEquality;
    spec.keepsInputs = h.keepsInputs;
    spec.sizeCost = h.perByte;
    if (h.prepare !== null) spec.prepare = h.prepare;
    spec.componentId = h.component;
    spec.semanticVersion = h.version;
    cost = h.cost;
    kernel = h.kernel;
    batchKernel = h.batchKernel;
    laneKernel = h.laneKernel;
    if (set !== null && h.setKernel !== null) {
      set.kernel = h.setKernel;
      set.rows = h.rows;
    }
    if (window !== null && h.windowKernel !== null) {
      window.kernel = h.windowKernel;
      window.frameSensitive = h.frameSensitive;
    }
    if (laneKernel !== null) {
      if (generic) {
        throw engineError(
          "invalid_parameter_value",
          `function ${d.name}: kernel ${h.name} is a lane kernel, which takes concrete scalar argument and result types`,
        );
      }
      laneForms = resolveLaneForms(d.name, argTypes, res);
    }
  }
  // The call notation: parameter names, VARIADIC, and the defaults, whose count the call forms read
  // (defaults holds placeholders; defaultExprs the expressions a call inserts).
  if (d.params.some((p) => p.name !== "")) spec.paramNames = d.params.map((p) => p.name);
  spec.variadic = d.params.length > 0 && d.params[d.params.length - 1]!.variadic;
  const notation = resolveCallNotation(spec, {
    slots: generic ? slots : null,
    argTypes,
    rule: generic ? rule : null,
  });
  const first = d.params.findIndex((p) => p.default !== null);
  const defaultExprs = first < 0 ? [] : d.params.slice(first).map((p) => p.default!);
  const entry = new HostFuncEntry(
    d.name,
    spec,
    argTypes,
    res,
    cost,
    kernel,
    batchKernel,
    laneKernel,
    laneForms,
    kfacts,
    generic ? slots : null,
    generic ? rule : null,
    { ...notation, defaults: defaultExprs.map(() => nullValue()) },
  );
  entry.def = d;
  entry.defaultExprs = first < 0 ? null : defaultExprs;
  entry.unavailable = reason;
  entry.set = set;
  entry.window = window;
  return entry;
}

// bindFuncDef is definition d's registry entry in database snap: bound to its kernel, or unavailable
// (a call fails with XX002) when the environment lacks the kernel or registers another version.
// null when its types no longer resolve.
export function bindFuncDef(
  snap: Snapshot,
  reg: HostFunctions | null,
  d: FuncDef,
): HostFuncEntry | null {
  let sig: { args: FuncBoundType[]; result: FuncBoundType };
  try {
    sig = boundSignature(snap, d);
  } catch {
    return null;
  }
  const k = lookupKernel(reg, d.kernel);
  let reason: string | null = null;
  if (k.engine === null && k.host === null) {
    reason = `kernel ${d.kernel} is not registered`;
  } else if (kernelVersion(k) !== d.version) {
    reason = `the database was written with kernel ${d.kernel} version ${d.version}, but version ${kernelVersion(k)} is registered`;
  } else if (checkContract(k, d.name, sig.args, sig.result, d.window) !== null) {
    reason = `the registered kernel ${d.kernel} no longer accepts its signature`;
  }
  try {
    return funcEntryOf(reg, d, sig.args, sig.result, k, reason);
  } catch (e) {
    if (reason !== null) return null;
    try {
      return funcEntryOf(reg, d, sig.args, sig.result, k, (e as Error).message);
    } catch {
      return null;
    }
  }
}

// funcRegistry is the database's view of the environment's host registry: the registry itself when
// the database has no definitions, else its preloaded functions followed by its function definitions
// in key order (ids from fileBase), then its operator, aggregate and cast definitions bound after the
// preloaded ones (opdef.ts bindDefinitions), built once per catalog generation. With definitions and no registry of
// the environment's, the view is over the environment's empty one.
export function funcRegistry(snap: Snapshot, env: Environment): HostFunctions | null {
  const base = env.hostFunctions();
  if (!snap.hasDefinitions()) return base;
  const c = snap.fnReg;
  if (c !== null && c.env === env && c.gen === snap.catGen) return c.reg;
  const b = base ?? env.definitionBase();
  const defs: HostFuncEntry[] = [];
  for (const d of snap.functionsSorted()) {
    const e = bindFuncDef(snap, b, d);
    if (e !== null) defs.push(e);
  }
  let reg = b.withDefinitions(defs);
  // The operators, aggregates and casts follow, bound to the functions above (opdef.ts).
  if (snap.operators.size + snap.aggregates.size + snap.casts.size > 0) {
    reg = bindDefinitions(snap, env, reg);
  }
  snap.fnReg = { env, gen: snap.catGen, reg };
  return reg;
}

// coerceDomainArgs wraps each argument out[p] of a definition's domain-typed parameter p in the
// coercion to that domain (or, for an array of a domain, to each element's domain): the argument is
// converted to the domain's base, and the domain's NOT NULL and CHECKs applied, as PostgreSQL's
// coercion of a function argument to a domain parameter does (a literal 0 into posint is 23514). A
// domain-typed result is not checked: PostgreSQL does not check what an internal function returns.
// A null out[p] is skipped.
export function coerceDomainArgs(
  scope: Scope,
  fn: HostFuncEntry,
  out: (RExpr | null)[],
  params: ParamTypes | null,
): void {
  const def = fn.def;
  if (def === null) return;
  const snap = scope.catalog.typeCatalogSnap();
  for (let p = 0; p < out.length; p++) {
    const a = out[p];
    if (a === null || a === undefined || p >= def.params.length) continue;
    const [base, array] = cutArraySuffix(def.params[p]!.type);
    const d = snap.domains.get(base);
    if (d === undefined) continue;
    const plan = scope.catalog.domainPlan(
      { kind: "scalar", scalar: "i32" },
      { name: base, element: array },
      params ?? new ParamTypes(),
    );
    if (plan === null) continue;
    const ty = array ? arrayT(d.type) : d.type;
    out[p] = {
      kind: "domainCoerce",
      operand: a,
      plan,
      label: null,
      assign: {
        colType: snap.resolveColType(ty),
        typmod: {
          decimal: d.decimal,
          varcharLen: d.varcharLen,
          temporal: d.temporal,
          host: hostTypmodOf(d.type),
        },
      },
    };
  }
}

// resolveFuncDefault resolves definition fn's DEFAULT for parameter p where a call omits it: the
// expression converted to the parameter's type, in a scope of its own (no column is visible), into
// the calling statement's params (a volatile or stable default makes the call so).
export function resolveFuncDefault(
  scope: Scope,
  fn: HostFuncEntry,
  p: number,
  def: DefaultDef,
  params: ParamTypes,
): RExpr {
  const cast: Expr = {
    kind: "cast",
    inner: def.expr,
    typeName: fn.def!.params[p]!.type,
    typeMod: null,
  };
  const empty = new Scope([], scope.catalog, null, false);
  return resolve(empty, cast, null, { collecting: false, groupKeys: [], specs: [] }, params).node;
}

// fileDefCall reports whether call node n calls a function definition of the database (whose
// persisted uses name the definition, never record a host dependency).
export function fileDefCall(n: RExpr): boolean {
  if (n.kind === "hostFunc" && n.fn.def !== null) return true;
  return kregOf(n)?.def === true;
}

// rexprCallsFuncDef reports whether a resolved expression calls a database's function definition
// anywhere.
export function rexprCallsFuncDef(node: RExpr): boolean {
  return fileDefCall(node) || estimatorExpressionChildren(node).some(rexprCallsFuncDef);
}

// rexprCallsHostDef reports whether a resolved expression calls a database's function definition
// bound to a host kernel (not an engine kernel's built-in node).
export function rexprCallsHostDef(node: RExpr): boolean {
  return (
    (node.kind === "hostFunc" && node.fn.def !== null) ||
    estimatorExpressionChildren(node).some(rexprCallsHostDef)
  );
}
