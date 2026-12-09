// Typed kernels (spec/design/builtin-registration.md §3.2 item 3; extensibility.md §4.2.8): a host
// kernel reads its call's resolved static argument and result types through its context
// (HostContext.argType, resultType), as PostgreSQL's get_fn_expr_argtype and get_call_result_type
// read a call's. A call's types are described once, when the call is resolved — a concrete
// function's when it is registered, shared by every call — and the call node points at the
// description, so a kernel call reads them without allocating. Mirrors impl/go/host_typeinfo.go.

import type { ResolvedType } from "./executor.ts";
import type { HostPrepared } from "./host_prepare.ts";
import { rtName } from "./scope.ts";

// TypeKind classifies a TypeInfo: "unknown" (the unknown TypeInfo, and an argument whose type no
// context decided), "scalar" (one of jed's own scalar types or one a host registered — componentId
// tells them apart), "array" (elem is its element type), "range" (elem is its subtype), "composite"
// (a table's row type, a CREATE TYPE … AS (…) type, or an anonymous ROW(…) named "record"; numFields,
// fieldName and fieldType read its fields) or "enum" (numLabels and label read its labels in
// declaration order).
export type TypeKind = "unknown" | "scalar" | "array" | "range" | "composite" | "enum";

// TypeInfo describes one resolved SQL type, as a call's argument or result: its name, its kind and,
// for a container, what it contains. A domain is described as its base type, which is how every
// resolver sees a domain value. A type modifier (numeric(10,2), varchar(5)) is not part of it, as it
// is not part of PostgreSQL's get_fn_expr_argtype.
//
// A TypeInfo is read-only and built by the engine: its methods allocate nothing, and it stays valid
// after the call (it describes the call as resolved; an enum's labels are those of the statement's
// catalog). UNKNOWN_TYPE_INFO describes no type: its kind is "unknown" and its name "unknown".
export class TypeInfo {
  private readonly k: TypeKind;
  private readonly n: string;
  private readonly component: string;
  private readonly el: TypeInfo | null;
  private readonly fieldNames: readonly string[];
  private readonly fieldTypes: readonly TypeInfo[];
  private readonly labels: readonly string[];

  // (engine-internal: a TypeInfo is built by describeType.)
  constructor(
    kind: TypeKind,
    name: string,
    componentId: string = "",
    elem: TypeInfo | null = null,
    fieldNames: readonly string[] = NONE,
    fieldTypes: readonly TypeInfo[] = NO_TYPES,
    labels: readonly string[] = NONE,
  ) {
    this.k = kind;
    this.n = name;
    this.component = componentId;
    this.el = elem;
    this.fieldNames = fieldNames;
    this.fieldTypes = fieldTypes;
    this.labels = labels;
  }

  // kind is the type's kind.
  kind(): TypeKind {
    return this.k;
  }

  // name is the type's name as jed spells it: a scalar's canonical name ("i64", "text", "boolean",
  // "uuid", a host type's registered name), "T[]" for an array of T, a range type's name
  // ("i64range"), an enum's or a named composite's name, "record" for an anonymous ROW(…), and
  // "unknown" for the unknown TypeInfo.
  name(): string {
    return this.n;
  }

  // componentId is the component identity of the registration that defined a scalar type: the
  // identity a host type was registered with, and "" for jed's own types (the reserved component).
  // It is "" for every other kind.
  componentId(): string {
    return this.component;
  }

  // elem is an array's element type or a range's subtype; the unknown TypeInfo for any other kind.
  elem(): TypeInfo {
    return this.el ?? UNKNOWN_TYPE_INFO;
  }

  // numFields is a composite type's field count; 0 for any other kind.
  numFields(): number {
    return this.fieldNames.length;
  }

  // fieldName is the name of a composite type's field i (0-based, in declaration order). It throws a
  // RangeError when i is out of range.
  fieldName(i: number): string {
    return at(this.fieldNames, i);
  }

  // fieldType is the type of a composite type's field i (0-based). It throws a RangeError when i is
  // out of range.
  fieldType(i: number): TypeInfo {
    return at(this.fieldTypes, i);
  }

  // numLabels is an enum type's label count; 0 for any other kind.
  numLabels(): number {
    return this.labels.length;
  }

  // label is an enum type's label i (0-based, in declaration order). It throws a RangeError when i is
  // out of range.
  label(i: number): string {
    return at(this.labels, i);
  }
}

const NONE: readonly string[] = [];
const NO_TYPES: readonly TypeInfo[] = [];

// at reads xs[i], a RangeError when i is out of range (as Go's index expression panics).
function at<T>(xs: readonly T[], i: number): T {
  if (!Number.isInteger(i) || i < 0 || i >= xs.length) {
    throw new RangeError(`index ${i} out of range [0, ${xs.length})`);
  }
  return xs[i]!;
}

// UNKNOWN_TYPE_INFO is the TypeInfo of no type (Go's zero TypeInfo).
export const UNKNOWN_TYPE_INFO = new TypeInfo("unknown", "unknown");

// builtinInfos caches the descriptions of jed's own inline scalar types, which every call of a
// built-in-typed argument shares: built once, read-only after.
const builtinInfos = new Map<string, TypeInfo>();

// describeType is t's description. A built-in scalar's is shared; every other is built here (at
// resolve or registration, never per call).
export function describeType(t: ResolvedType): TypeInfo {
  switch (t.kind) {
    case "null":
      return UNKNOWN_TYPE_INFO;
    case "host":
      if (!t.t.preloaded()) return new TypeInfo("scalar", t.t.name, t.t.componentId);
      break;
    case "array":
      return new TypeInfo("array", rtName(t), "", describeType(t.elem));
    case "range":
      return new TypeInfo("range", rtName(t), "", describeType(t.elem));
    case "composite":
      return new TypeInfo(
        "composite",
        rtName(t),
        "",
        null,
        t.fields.map((f) => f.name),
        t.fields.map((f) => describeType(f.type)),
      );
    case "enum":
      return new TypeInfo(
        "enum",
        rtName(t),
        "",
        null,
        NONE,
        NO_TYPES,
        t.t.labels.map((l) => l.label),
      );
  }
  // jed's own scalar type (a preloaded one entered through the host-type path included): its
  // component is the reserved "".
  const name = rtName(t);
  let d = builtinInfos.get(name);
  if (d === undefined) {
    d = new TypeInfo("scalar", name);
    builtinInfos.set(name, d);
  }
  return d;
}

// HostCallInfo is what a host call gives its kernel's context beyond the registration: the call's
// argument types (one per argument the kernel receives) and result type, whether the VARIADIC keyword
// passed the variadic parameter as an array, and the call's prepared state. A concrete function's
// calls share its registration's (HostFuncEntry.staticInfo); a generic call, a call through the
// VARIADIC keyword and a call with a prepare hook have their own, built at resolve.
export type HostCallInfo = {
  readonly args: readonly TypeInfo[];
  readonly result: TypeInfo;
  variadic: boolean;
  prep: HostPrepared | null;
};

// callInfoOf describes a call whose kernel arguments are of types args and whose result is of type
// result.
export function callInfoOf(args: readonly ResolvedType[], result: ResolvedType): HostCallInfo {
  return {
    args: args.map(describeType),
    result: describeType(result),
    variadic: false,
    prep: null,
  };
}

// ownCallInfo returns info itself when it is the call node's own (not the registration's shared one,
// shared), else a copy the node may change.
export function ownCallInfo(info: HostCallInfo | null, shared: HostCallInfo | null): HostCallInfo {
  if (info !== null && info !== shared) return info;
  const from = info ?? shared;
  return {
    args: from?.args ?? NO_TYPES,
    result: from?.result ?? UNKNOWN_TYPE_INFO,
    variadic: from?.variadic ?? false,
    prep: from?.prep ?? null,
  };
}
