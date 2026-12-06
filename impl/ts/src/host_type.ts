// Host types, host casts, host operators and host GiST opclasses (spec/design/host-types.md;
// mirrors impl/go/host_type.go).
//
// A host type is a name plus a text input and a text output. Its value is a CANONICAL BODY — the
// byte string the input produces — and equality and order are the body's bytes (host-types.md §1),
// so the engine never calls host code to compare, hash or key a value. On disk the body is a bytea
// for every byte rule (§8); only the type descriptor (code 25) is new. A host value carries its
// type's name and, once the engine has bound it, its registered entry, so it renders itself through
// the type's output.

import { EngineError, engineError } from "./errors.ts";
import { ALL_SCALAR_TYPES, type ScalarType, scalarTypeFromName } from "./types.ts";
import type { Value } from "./value.ts";

// HostTypeInput parses a host type's text form into its canonical body; it throws to fail. A thrown
// EngineError is raised as is; anything else is SQLSTATE 22P02 (invalid input syntax for type NAME).
// It must be a pure function of text.
export type HostTypeInput = (text: string) => Uint8Array;

// HostTypeOutput renders a host type's canonical body as text. It must be a pure function of body
// and cannot fail.
export type HostTypeOutput = (body: Uint8Array) => string;

// HostTypeSpec is the registration a host passes to EnvironmentBuilder.registerType
// (host-types.md §2). `version` defaults to 0; bump it when a change to the body format or its byte
// order would make stored values or index entries wrong.
export interface HostTypeSpec {
  name: string;
  componentId: string;
  version?: number;
  input: HostTypeInput;
  output: HostTypeOutput;
}

// HostGistOperatorSpec is one operator a GiST opclass accelerates: a host operator registered with
// this symbol, the opclass's type on the left, and `right` on the right.
export interface HostGistOperatorSpec {
  symbol: string;
  right: string;
}

// HostGistOpclassSpec is a GiST operator class for a host type (host-types.md §7). The index stores
// a bound for every row (leafKey of its body, the body itself by default) and, for every subtree, a
// bound covering its rows (union). A query `col SYMBOL q` descends only into subtrees whose bound is
// consistent with q, and every row found is rechecked by evaluating the operator.
export interface HostGistOpclassSpec {
  name: string;
  operators?: HostGistOperatorSpec[];
  leafKey?: (body: Uint8Array) => Uint8Array;
  union: (a: Uint8Array, b: Uint8Array) => Uint8Array;
  consistent: (bound: Uint8Array, symbol: string, query: Value) => boolean;
}

// CastContext says where a registered host cast applies (host-types.md §5.2).
export type CastContext = "explicit" | "assignment" | "implicit";

// HostCastSpec is the registration a host passes to EnvironmentBuilder.registerCast: a cast from
// `source` to `target` computed by the registered host function `function` (taking exactly source,
// returning target).
export interface HostCastSpec {
  source: string;
  target: string;
  function: string;
  context: CastContext;
}

// HostOperatorSpec is the registration a host passes to EnvironmentBuilder.registerOperator: the
// binary `symbol` over (`left`, `right`) bound to the host function `function` taking exactly those
// two types (extensibility.md §4.2.2).
export interface HostOperatorSpec {
  symbol: string;
  function: string;
  left: string;
  right: string;
}

// HostTypeEntry is a registered host type, or a placeholder for a persisted identity the environment
// does not provide (`unavailable` non-empty, no input/output).
export class HostTypeEntry {
  readonly name: string;
  readonly componentId: string;
  readonly version: number;
  readonly input: HostTypeInput | null;
  readonly output: HostTypeOutput | null;
  // The type's GiST opclass, or null. Set by registerGistOpclass on the builder's own entry; build()
  // copies entries, so an Environment built earlier never sees it.
  gist: HostGistEntry | null;
  // The reason the type cannot be used ("" for a registered type).
  readonly unavailable: string;

  constructor(
    name: string,
    componentId: string,
    version: number,
    input: HostTypeInput | null,
    output: HostTypeOutput | null,
    gist: HostGistEntry | null,
    unavailable: string,
  ) {
    this.name = name;
    this.componentId = componentId;
    this.version = version;
    this.input = input;
    this.output = output;
    this.gist = gist;
    this.unavailable = unavailable;
  }

  // clone copies the registration (the GiST opclass is re-pointed by the caller).
  clone(): HostTypeEntry {
    return new HostTypeEntry(
      this.name,
      this.componentId,
      this.version,
      this.input,
      this.output,
      this.gist,
      this.unavailable,
    );
  }

  // unavailableErr is the XX002 a statement touching an unavailable host type raises (§9).
  unavailableErr(): EngineError {
    return engineError(
      "collation_version_mismatch",
      `type ${JSON.stringify(this.name)} is not available: ${this.unavailable}`,
    );
  }
}

// placeholderEntry is an unavailable entry for a persisted identity.
export function placeholderEntry(
  name: string,
  componentId: string,
  version: number,
  reason: string,
): HostTypeEntry {
  return new HostTypeEntry(name, componentId, version, null, null, null, reason);
}

// HostSig is one declared type of a host function, cast or operator: a built-in scalar (its
// canonical name) or a host type.
export type HostSig = ScalarType | HostTypeEntry;

export function sigIsHost(t: HostSig): t is HostTypeEntry {
  return typeof t !== "string";
}

export function sigEqual(a: HostSig, b: HostSig): boolean {
  if (typeof a === "string" || typeof b === "string") return a === b;
  return a.name === b.name;
}

export function sameSig(a: readonly HostSig[], b: readonly HostSig[]): boolean {
  return a.length === b.length && a.every((t, i) => sigEqual(t, b[i]!));
}

// sigName is the type's name for messages and EXPLAIN.
export function sigName(t: HostSig): string {
  return typeof t === "string" ? t : t.name;
}

// hostGistOp is one (symbol, right type) pair a host opclass accelerates.
export type HostGistOp = { symbol: string; right: HostSig };

// HostGistEntry is a resolved host GiST opclass.
export class HostGistEntry {
  readonly name: string;
  readonly ops: HostGistOp[];
  readonly leafKey: ((body: Uint8Array) => Uint8Array) | null;
  readonly union: (a: Uint8Array, b: Uint8Array) => Uint8Array;
  readonly consistent: (bound: Uint8Array, symbol: string, query: Value) => boolean;

  constructor(
    name: string,
    ops: HostGistOp[],
    leafKey: ((body: Uint8Array) => Uint8Array) | null,
    union: (a: Uint8Array, b: Uint8Array) => Uint8Array,
    consistent: (bound: Uint8Array, symbol: string, query: Value) => boolean,
  ) {
    this.name = name;
    this.ops = ops;
    this.leafKey = leafKey;
    this.union = union;
    this.consistent = consistent;
  }

  // accelerates reports whether the opclass serves `col symbol right`.
  accelerates(symbol: string, right: HostSig): boolean {
    return this.ops.some((op) => op.symbol === symbol && sigEqual(op.right, right));
  }

  // leafBound is a row's GiST bound: leafKey of its body, or (a copy of) the body itself.
  leafBound(body: Uint8Array): Uint8Array {
    return this.leafKey === null ? body.slice() : this.leafKey(body);
  }

  // usable reports whether the opclass has its routines (not MISSING_HOST_GIST).
  usable(): boolean {
    return this !== MISSING_HOST_GIST;
  }
}

// MISSING_HOST_GIST is the opclass of a GiST index over a host type whose opclass this environment
// does not provide (an unavailable type, or one registered without an opclass): its bounds decode,
// but it has no routines, so no resident tree is built and the index is never used (§9). A commit
// still rewrites the R-tree from its unchanged leaf entries, with every interior bound empty — the
// empty union.
export const MISSING_HOST_GIST: HostGistEntry = new HostGistEntry(
  "",
  [],
  null,
  () => new Uint8Array(0),
  () => true,
);

// MAX_HOST_GIST_BOUND is the longest host GiST bound a row may produce (host-types.md §7.1): a node
// of GIST_FANOUT entries must fit a page.
export const MAX_HOST_GIST_BOUND = 1024;

// HostCastEntry is a registered cast (host-types.md §5.2).
export type HostCastEntry = {
  source: HostSig;
  target: HostSig;
  fn: number; // the host function id
  context: CastContext;
};

// HostOperatorEntry is a registered host operator (extensibility.md §4.2.2).
export type HostOperatorEntry = {
  symbol: string;
  left: HostSig;
  right: HostSig;
  fn: number;
};

// ---- names -----------------------------------------------------------------------------------

// isHostTypeName reports whether name is a valid host type name: a lowercase identifier of at most
// 63 bytes.
export function isHostTypeName(name: string): boolean {
  if (name === "" || name.length > 63) return false;
  for (let i = 0; i < name.length; i++) {
    const c = name.charCodeAt(i);
    const lower = c >= 0x61 && c <= 0x7a;
    const digit = c >= 0x30 && c <= 0x39;
    if (lower || c === 0x5f) continue;
    if (digit && i > 0) continue;
    return false;
  }
  return true;
}

const BUILTIN_TYPE_ALIASES = new Set([
  "record",
  "char",
  "character",
  "bpchar",
  "time",
  "varchar",
  "int4range",
  "int8range",
  "numrange",
  "tsrange",
  "tstzrange",
  "daterange",
  "i32range",
  "i64range",
]);

// builtinTypeName reports whether name is a built-in type name or alias.
export function builtinTypeName(name: string): boolean {
  return scalarTypeFromName(name) !== undefined || BUILTIN_TYPE_ALIASES.has(name);
}

// scalarSigOf resolves a declared built-in type name of a host function, cast or operator: a
// canonical scalar name or an alias; undefined otherwise.
export function scalarSigOf(name: string): ScalarType | undefined {
  if ((ALL_SCALAR_TYPES as readonly string[]).includes(name)) return name as ScalarType;
  return scalarTypeFromName(name);
}

// ---- values ----------------------------------------------------------------------------------

// hostValue builds a value of the host type named typeName with the given canonical body, to return
// from a host function or bind as a parameter. The body is taken as canonical: it is not run through
// the type's input. Returned from a host function, the value is bound to the declared result type in
// place, without a lookup or a new value (host-types.md §3 "Building a value"): it is built with its
// `entry` slot present (and empty) so binding it fills a field the value already has.
export function hostValue(typeName: string, body: Uint8Array): Value {
  return { kind: "host", type: typeName, body, entry: undefined };
}

// hostValueOf builds a value of a registered (or placeholder) host type from its body.
export type HostValue = Value & { kind: "host" };

export function hostValueOf(e: HostTypeEntry, body: Uint8Array): HostValue {
  return { kind: "host", type: e.name, body, entry: e };
}

// renderedHostValue rebuilds a host value received from another thread (the async transport): its
// type name, body and the output text the engine rendered — a value no host routine can reach
// again, so it carries a private entry whose output is that text.
export function renderedHostValue(typeName: string, body: Uint8Array, text: string): Value {
  const e = new HostTypeEntry(typeName, "", 0, null, () => text, null, "");
  return { kind: "host", type: typeName, body, entry: e };
}

// hostOutput renders a host value through its type's output. A value the engine never bound (a
// host printing its own unchecked value) or of an unavailable type gets a neutral form.
export function hostOutput(v: Value & { kind: "host" }): string {
  const out = v.entry?.output;
  if (out === null || out === undefined) {
    let hex = "";
    for (const b of v.body) hex += b.toString(16).padStart(2, "0");
    return `${v.type}:\\x${hex}`;
  }
  return out(v.body);
}

// bindHost attaches a host value to the expected type entry: a value built with hostValue carries
// only a type name. A value of another type is 22000.
export function bindHost(v: HostValue, e: HostTypeEntry): HostValue {
  if (v.entry === e) return v;
  if (v.type !== e.name) {
    throw engineError(
      "data_exception",
      `a value of host type ${v.type} where ${e.name} was expected`,
    );
  }
  return hostValueOf(e, v.body);
}

// parseHost runs a host type's input over text (the I/O cast, a literal, a text parameter): a host
// EngineError passes through; any other error is 22P02.
export function parseHost(e: HostTypeEntry, text: string): HostValue {
  if (e.unavailable !== "" || e.input === null) throw e.unavailableErr();
  let body: Uint8Array;
  try {
    body = e.input(text);
  } catch (err) {
    if (err instanceof EngineError) throw err;
    throw engineError(
      "invalid_text_representation",
      `invalid input syntax for type ${e.name}: "${text}"`,
    );
  }
  return hostValueOf(e, body);
}

// ---- persisted descriptors -------------------------------------------------------------------

// TYPE_CODE_HOST is the stable type code of a host type (host-types.md §8, format v67).
export const TYPE_CODE_HOST = 25;

// HostTypeRef is a persisted reference to a host type: its identity as the file records it (§8),
// bound to the environment's entry (or an unavailable placeholder) when the catalog is loaded or the
// type is named in DDL.
export type HostTypeRef = {
  name: string;
  componentId: string;
  version: number;
  entry: HostTypeEntry | null;
};

// hostRefOf makes a bound reference from a registered entry.
export function hostRefOf(e: HostTypeEntry): HostTypeRef {
  return { name: e.name, componentId: e.componentId, version: e.version, entry: e };
}

// refEntry is the entry a reference is bound to, or a not-registered placeholder for an unbound one.
export function refEntry(ref: HostTypeRef): HostTypeEntry {
  return (
    ref.entry ?? placeholderEntry(ref.name, ref.componentId, ref.version, "it is not registered")
  );
}

// validHostDescriptor reports whether a decoded descriptor is well-formed (XX001 otherwise).
export function validHostDescriptor(name: string, componentId: string): boolean {
  return isHostTypeName(name) && !builtinTypeName(name) && componentId !== "";
}

// ---- registration ----------------------------------------------------------------------------

// The binary operator symbols jed lexes that are not overloadable (comparisons and the regular
// expression operators), for registerOperator's 42601-vs-0A000 split.
const NON_OVERLOADABLE_SYMBOLS = ["=", "<>", "!=", "<", ">", "<=", ">=", "~", "~*", "!~", "!~*"];

// HostRegistration is the mutable host-extension state of an EnvironmentBuilder.
export type HostRegistration = {
  types: HostTypeEntry[];
  casts: HostCastEntry[];
  operators: HostOperatorEntry[];
};

// builtinOperatorAcceptsHook runs the built-in resolution of a binary symbol over two typed NULLs of
// built-in types (set by host_resolve.ts, which owns the resolver).
let builtinOperatorAcceptsHook:
  | ((symbol: string, left: ScalarType, right: ScalarType) => boolean)
  | null = null;

export function setBuiltinOperatorAcceptsHook(
  f: (symbol: string, left: ScalarType, right: ScalarType) => boolean,
): void {
  builtinOperatorAcceptsHook = f;
}

// builtinOperatorAccepts reports whether the built-in resolution of symbol accepts operands of types
// left and right (extensibility.md §4.2.2: a registration it would always shadow is 42723).
function builtinOperatorAccepts(symbol: string, left: HostSig, right: HostSig): boolean {
  if (sigIsHost(left) || sigIsHost(right)) {
    // The built-ins accept a host operand only in `||` beside text (host-types.md §3).
    if (symbol !== "||") return false;
    const other = sigIsHost(left) ? right : left;
    return !sigIsHost(other) && (other === "text" || other === "bpchar");
  }
  if (builtinOperatorAcceptsHook === null) return false;
  try {
    return builtinOperatorAcceptsHook(symbol, left, right);
  } catch {
    return false;
  }
}

export function findHostType(types: readonly HostTypeEntry[], name: string): HostTypeEntry | null {
  for (const e of types) if (e.name === name) return e;
  return null;
}

// sigType resolves a declared type name of a host function, cast or operator: a built-in scalar name
// or a registered host type (42704 otherwise).
export function sigType(types: readonly HostTypeEntry[], name: string): HostSig {
  const s = scalarSigOf(name);
  if (s !== undefined) return s;
  const e = findHostType(types, name.toLowerCase());
  if (e !== null) return e;
  throw engineError("undefined_object", `type ${JSON.stringify(name)} does not exist`);
}

// registerHostType validates and adds a host type (host-types.md §2): 42602 for a name that is not a
// lowercase identifier, 42710 for a built-in type name or a host type already registered, and 22023
// for an empty component identity or a missing input or output.
export function registerHostType(reg: HostRegistration, t: HostTypeSpec): void {
  if (typeof t.name !== "string" || !isHostTypeName(t.name)) {
    throw engineError("invalid_name", `invalid host type name ${JSON.stringify(t.name)}`);
  }
  if (builtinTypeName(t.name) || findHostType(reg.types, t.name) !== null) {
    throw engineError("duplicate_object", `type ${JSON.stringify(t.name)} already exists`);
  }
  if (typeof t.componentId !== "string" || t.componentId === "") {
    throw engineError(
      "invalid_parameter_value",
      `host type ${t.name}: component identity must not be empty`,
    );
  }
  if (typeof t.input !== "function" || typeof t.output !== "function") {
    throw engineError(
      "invalid_parameter_value",
      `host type ${t.name}: input and output are required`,
    );
  }
  const version = t.version ?? 0;
  if (!Number.isInteger(version) || version < 0 || version > 0xffffffff) {
    throw engineError("invalid_parameter_value", `host type ${t.name}: version must be a u32`);
  }
  reg.types.push(new HostTypeEntry(t.name, t.componentId, version, t.input, t.output, null, ""));
}

// registerHostGistOpclass gives a registered host type its GiST operator class (host-types.md §7):
// 42704 for an unknown type, 42710 when the type already has one, 42602 for an empty name, 22023 for
// a missing union or consistent, and 42883 for an operator that is not a registered host operator.
export function registerHostGistOpclass(
  reg: HostRegistration,
  typeName: string,
  op: HostGistOpclassSpec,
): void {
  const e = findHostType(reg.types, typeName);
  if (e === null) {
    throw engineError("undefined_object", `type ${JSON.stringify(typeName)} does not exist`);
  }
  if (e.gist !== null) {
    throw engineError(
      "duplicate_object",
      `type ${JSON.stringify(typeName)} already has a GiST operator class`,
    );
  }
  if (typeof op.name !== "string" || op.name === "") {
    throw engineError("invalid_name", `host type ${e.name}: GiST opclass name must not be empty`);
  }
  if (typeof op.union !== "function" || typeof op.consistent !== "function") {
    throw engineError(
      "invalid_parameter_value",
      `host type ${e.name}: GiST opclass needs union and consistent`,
    );
  }
  const ops: HostGistOp[] = [];
  for (const o of op.operators ?? []) {
    const right = sigType(reg.types, o.right);
    const found = reg.operators.some(
      (ho) => ho.symbol === o.symbol && ho.left === e && sigEqual(ho.right, right),
    );
    if (!found) {
      throw engineError(
        "undefined_function",
        `operator does not exist: ${e.name} ${o.symbol} ${sigName(right)}`,
      );
    }
    ops.push({ symbol: o.symbol, right });
  }
  e.gist = new HostGistEntry(op.name, ops, op.leafKey ?? null, op.union, op.consistent);
}

// A host function as registration needs it: its name, argument types and result.
type FnSig = { name: string; argTypes: readonly HostSig[]; result: HostSig };

// registerHostCast adds a cast (host-types.md §5.2): 42704 for an unknown type, 0A000 when neither
// type is a host type, 42P17 when they are the same, 42883 when no such function is registered, and
// 42710 when the cast is already registered.
export function registerHostCast(
  reg: HostRegistration,
  functions: readonly FnSig[],
  c: HostCastSpec,
): void {
  const src = sigType(reg.types, c.source);
  const dst = sigType(reg.types, c.target);
  if (!sigIsHost(src) && !sigIsHost(dst)) {
    throw engineError(
      "feature_not_supported",
      "a cast between two built-in types cannot be registered",
    );
  }
  if (sigEqual(src, dst)) {
    throw engineError(
      "invalid_object_definition",
      "source data type and target data type are the same",
    );
  }
  const fn = functions.findIndex(
    (f) => f.name === c.function && sameSig(f.argTypes, [src]) && sigEqual(f.result, dst),
  );
  if (fn < 0) {
    throw engineError(
      "undefined_function",
      `function ${c.function}(${sigName(src)}) returning ${sigName(dst)} does not exist`,
    );
  }
  if (reg.casts.some((x) => sigEqual(x.source, src) && sigEqual(x.target, dst))) {
    throw engineError(
      "duplicate_object",
      `cast from type ${sigName(src)} to type ${sigName(dst)} already exists`,
    );
  }
  const context = c.context;
  if (context !== "explicit" && context !== "assignment" && context !== "implicit") {
    throw engineError("invalid_parameter_value", `unknown cast context ${String(context)}`);
  }
  reg.casts.push({ source: src, target: dst, fn, context });
}

// registerHostOperator binds a binary operator symbol (extensibility.md §4.2.2): 42601 for a symbol
// jed does not lex, 0A000 for one that cannot be overloaded, 42704 for an unknown type, 42883 when no
// such function is registered, and 42723 when the operator is already registered or a built-in
// operator already accepts the operand types.
export function registerHostOperator(
  reg: HostRegistration,
  functions: readonly FnSig[],
  overloadable: readonly string[],
  o: HostOperatorSpec,
): void {
  const symbol = o.symbol;
  if (!overloadable.includes(symbol)) {
    if (NON_OVERLOADABLE_SYMBOLS.includes(symbol)) {
      throw engineError("feature_not_supported", `operator ${symbol} cannot be overloaded`);
    }
    throw engineError("syntax_error", `${JSON.stringify(symbol)} is not an operator`);
  }
  const l = sigType(reg.types, o.left);
  const r = sigType(reg.types, o.right);
  const fn = functions.findIndex((f) => f.name === o.function && sameSig(f.argTypes, [l, r]));
  if (fn < 0) {
    throw engineError(
      "undefined_function",
      `function ${o.function}(${sigName(l)}, ${sigName(r)}) does not exist`,
    );
  }
  const dup = reg.operators.some(
    (x) => x.symbol === symbol && sigEqual(x.left, l) && sigEqual(x.right, r),
  );
  if (dup || builtinOperatorAccepts(symbol, l, r)) {
    throw engineError(
      "duplicate_function",
      `operator ${symbol}(${sigName(l)}, ${sigName(r)}) already exists`,
    );
  }
  reg.operators.push({ symbol, left: l, right: r, fn });
}

// remapSig re-points a host signature type through an entry map (freezing / thawing a registry).
export function remapSig(t: HostSig, remap: Map<HostTypeEntry, HostTypeEntry>): HostSig {
  if (typeof t === "string") return t;
  return remap.get(t) ?? t;
}

// copyRegistration copies host type entries (and their opclasses) and re-points every signature in
// the casts and operators to the copies, so a builder and the environments it builds never share a
// mutable entry. remap receives the old → new entry map for the caller's functions.
export function copyRegistration(
  reg: HostRegistration,
  remap: Map<HostTypeEntry, HostTypeEntry>,
): HostRegistration {
  const types: HostTypeEntry[] = [];
  for (const e of reg.types) {
    const c = e.clone();
    remap.set(e, c);
    types.push(c);
  }
  for (const c of types) {
    if (c.gist !== null) {
      const g = c.gist;
      c.gist = new HostGistEntry(
        g.name,
        g.ops.map((op) => ({ symbol: op.symbol, right: remapSig(op.right, remap) })),
        g.leafKey,
        g.union,
        g.consistent,
      );
    }
  }
  return {
    types,
    casts: reg.casts.map((c) => ({
      ...c,
      source: remapSig(c.source, remap),
      target: remapSig(c.target, remap),
    })),
    operators: reg.operators.map((o) => ({
      ...o,
      left: remapSig(o.left, remap),
      right: remapSig(o.right, remap),
    })),
  };
}
