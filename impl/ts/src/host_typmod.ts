// Host type modifiers (spec/design/host-types.md §2.5, layout-classes.md §13.5; mirrors
// impl/go/host_typmod.go). A type registered with a `typmod` takes PostgreSQL's typmod: `bounded(3)`
// runs typmod_in over the written modifiers to an int32, which a declared use records in its type (the
// host Type's `typmod`, persisted in the descriptor, §8) and an expression carries in its Typmod
// (`host`). typmod_apply coerces a value to it where PostgreSQL applies a length coercion: a store
// into a column, field, domain base or array element declared with it (explicit false), and an
// explicit cast or typed literal naming it (explicit true, the hostTypmod node). Comparison,
// unification and matching ignore it.

import { type BinaryOp, type TypeMod, modifierText } from "./ast.ts";
import { encodeInt, encodeTerminated } from "./encoding.ts";
import type { Meter } from "./cost.ts";
import { COSTS } from "./costs.ts";
import { arrayElementTypmod } from "./eval_ops.ts";
import { EngineError, engineError } from "./errors.ts";
import type { RExpr } from "./executor.ts";
import {
  bindCarried,
  type HostTypeEntry,
  hostIntValueOf,
  hostValueOf,
  readTypmodInput,
} from "./host_type.ts";
import type { Typmod } from "./resolve.ts";
import type { InputZone } from "./timezone.ts";
import {
  type DecimalTypmod,
  hostLayoutCarrier,
  inRange,
  type ScalarType,
  type TemporalTypmod,
  type Type,
  withHostTypmod,
} from "./types.ts";
import type { Value } from "./value.ts";

// hostTypmodIn reads the type modifier tm written after host type e's name (host-types.md §2.5): null
// for none; 0A000 when e takes none (§2, as on a built-in type that takes none); else typmod_in over
// the modifiers, its EngineError raised as is, any other error 22023, and a negative typmod 22023. A
// modifier already read (tm.hostTypmod, a resolved type spelled back) is taken as is.
export function hostTypmodIn(e: HostTypeEntry, tm: TypeMod | null): number | null {
  if (tm === null) return null;
  if (!e.hasTypmod()) {
    throw engineError(
      "feature_not_supported",
      `a type modifier is not supported for type ${e.name}`,
    );
  }
  if (tm.hostTypmod !== undefined) return tm.hostTypmod;
  const reader = e.hostModifier!;
  let v: number;
  try {
    if (reader.textIn !== undefined) v = reader.textIn(modifierText(tm, false));
    else {
      if (tm.identifiers) throw engineError("syntax_error", "expected an integer type modifier");
      const mods: bigint[] = [];
      if (tm.precision !== null) mods.push(tm.precision);
      if (tm.scale !== null) mods.push(tm.scale);
      v = reader.in(mods);
    }
  } catch (err) {
    if (err instanceof EngineError) throw err;
    throw invalidTypmod(e);
  }
  if (typeof v !== "number" || !Number.isInteger(v) || v > 0x7fffffff) throw invalidTypmod(e);
  if (v < 0) {
    throw engineError(
      "invalid_parameter_value",
      `typmod_in for type ${e.name} returned a negative typmod`,
    );
  }
  // The class rule runs where typmod_in does, and its result is checked there (layout-classes.md
  // §13.7 7i item 2).
  if (e.classRule !== null) e.checkClassRule(v);
  return v;
}

function invalidTypmod(e: HostTypeEntry): EngineError {
  return engineError("invalid_parameter_value", `invalid type modifier for type ${e.name}`);
}

// hostDeclType is a declared host type ut (a userType result) written with modifier tm: ut carrying
// its typmod. null when ut is no host type, leaving the caller its own rule for a modifier on a
// database type.
export function hostDeclType(ut: Type, tm: TypeMod | null): Type | null {
  if (ut.kind !== "host" || ut.entry === null || ut.entry.preloaded()) return null;
  return withHostTypmod(ut, hostTypmodIn(ut.entry, tm));
}

// declArrayElem resolves the element of a declaration elem[] written with modifier tm (array.md §13):
// a host element that registers a typmod takes it into its type; any other element's typmod is
// arrayElementTypmod's.
export function declArrayElem(
  elem: Type,
  tm: TypeMod | null,
): {
  elem: Type;
  decimal: DecimalTypmod | null;
  varcharLen: number | null;
  temporal: TemporalTypmod | null;
} {
  if (tm !== null && elem.kind === "host" && elem.entry?.hasTypmod()) {
    return {
      elem: withHostTypmod(elem, hostTypmodIn(elem.entry, tm)),
      decimal: null,
      varcharLen: null,
      temporal: null,
    };
  }
  return { elem, ...arrayElementTypmod(elem, tm) };
}

// hostTypmodName is host type e named with typmod tm: its name followed by typmod_out (`bounded(3)`),
// as jed names a built-in type with its modifier.
export function hostTypmodName(e: HostTypeEntry, tm: number | null): string {
  if (tm === null || e.typmodOut === null) return e.name;
  return e.name + e.typmodOut(tm);
}

// hostRefName is a persisted host type's name with its use's typmod.
export function hostRefName(t: Type & { kind: "host" }): string {
  const tm = t.typmod ?? null;
  if (tm !== null && t.entry !== null) return hostTypmodName(t.entry, tm);
  return t.name;
}

// applyTypmod coerces v, a value of host type e (or NULL), to typmod tm by typmod_apply (host-types.md
// §2.5). Its error is raised as a host function's is; a result its class cannot hold is the class's
// error (22003 for an integer, 22000 for a bytes(n) of the wrong width).
export function applyTypmod(e: HostTypeEntry, v: Value, tm: number, explicit: boolean): Value {
  if (v.kind !== "host") return v;
  if (e.unavailable !== "") throw e.unavailableErr();
  if (v.carried !== undefined) {
    // A float, decimal, interval or jsonb class's typmod_apply, over its class's built-in value
    // (builtin-registration.md §7 step 6c item 6d); a decimal result is checked against its class's
    // limits.
    if (e.classTypmodApply === null) throw e.unavailableErr();
    return bindCarried(e.classTypmodApply(v.carried, tm, explicit), e);
  }
  if (e.isInt) {
    if (e.intTypmodApply === null || v.int === undefined) throw e.unavailableErr();
    const n = e.intTypmodApply(v.int, tm, explicit);
    if (typeof n !== "bigint") {
      throw engineError(
        "data_exception",
        `a value of host type ${e.name} must be built from an integer`,
      );
    }
    e.checkInt(n);
    return hostIntValueOf(e, n);
  }
  if (e.typmodApply === null || v.body === undefined) throw e.unavailableErr();
  const body = e.typmodApply(v.body, tm, explicit);
  if (!(body instanceof Uint8Array)) {
    throw engineError("data_exception", `a value of host type ${e.name} must be built from bytes`);
  }
  e.checkBytes(body.length);
  return hostValueOf(e, body);
}

// hostTypmodNode wraps node, a value of host type e (or an array of one when array), in the explicit
// coercion to typmod tm (a cast or typed literal naming `e(m)`, host-types.md §2.5) — unless the
// expression already has that typmod (have, its deriveTypmod), which PostgreSQL does not re-apply.
export function hostTypmodNode(
  node: RExpr,
  e: HostTypeEntry,
  tm: number | null,
  have: Typmod,
  array: boolean,
): RExpr {
  if (tm === null || node.kind === "constNull" || (have.host !== null && have.host === tm)) {
    return node;
  }
  return { kind: "hostTypmod", operand: node, entry: e, typmod: tm, array, explicit: true };
}

// evalHostTypmod evaluates a hostTypmod node's coercion of v: one operator_eval per typmod_apply call
// — per non-NULL element of an array (cost.md §3, host-types.md §2.5).
export function evalHostTypmod(e: RExpr & { kind: "hostTypmod" }, v: Value, m: Meter): Value {
  if (v.kind !== "array") {
    if (v.kind === "null") return v;
    m.charge(COSTS.operatorEval);
    return applyTypmod(e.entry, v, e.typmod, e.explicit);
  }
  const out: Value[] = new Array(v.elements.length);
  for (let i = 0; i < v.elements.length; i++) {
    const el = v.elements[i]!;
    if (el.kind === "null") {
      out[i] = el;
      continue;
    }
    m.charge(COSTS.operatorEval);
    out[i] = applyTypmod(e.entry, el, e.typmod, e.explicit);
  }
  return { kind: "array", dims: v.dims, lbounds: v.lbounds, elements: out };
}

// hostTypmodInputNode is the cast of text node to host type e written with typmod tm when e has a
// typmod input (host-types.md §2.5): one hostTypmod node over the text, which its typmod input reads
// (evalHostTypmodInput), in place of the I/O cast and typmod_apply.
export function hostTypmodInputNode(node: RExpr, e: HostTypeEntry, tm: number): RExpr {
  return { kind: "hostTypmod", operand: node, entry: e, typmod: tm, array: false, explicit: true };
}

// evalHostTypmodInput evaluates a hostTypmod node over text (hostTypmodInputNode): its type's typmod
// input reads the text under the node's typmod, in session iz when the input reads one — one
// operator_eval for the I/O cast and one for the typmod call (host-types.md §2.5).
export function evalHostTypmodInput(
  e: RExpr & { kind: "hostTypmod" },
  text: string,
  iz: InputZone | undefined,
  m: Meter,
): Value {
  m.charge(2n * COSTS.operatorEval);
  return readTypmodInput(e.entry, text, e.typmod, iz);
}

// storeHostTypmod applies a declared typmod to a value stored into a host column, field, domain base
// or array element (explicit false), charging the statement's meter when the store has one.
export function storeHostTypmod(
  v: Value,
  e: HostTypeEntry,
  tm: number | null,
  iz: InputZone,
): Value {
  if (tm === null || v.kind !== "host") return v;
  if (iz.meter !== null) iz.meter.charge(COSTS.operatorEval);
  return applyTypmod(e, v, tm, false);
}

// HostKeyUse is a key column's host use when a class rule makes the class it stores in differ from its
// type's registered class (layout-classes.md §13.7 7i item 6). A probe value of the type — a
// constant, a parameter, an outer or sibling row's column — is keyed into the use's class, and one
// the class cannot hold matches nothing or moves its bound (hostProbe). null for every other key
// column, whose probes key by the value's own class as before. carrier is the use's class carrier:
// an integer, "uuid" for bytes(width), or "bytea" for varbytes.
export type HostKeyUse = { carrier: ScalarType; width: number };

// hostKeyUse is the key use of a bare host column of type t (null unless its use's recorded class
// differs from its bound type's registered class).
export function hostKeyUse(t: Type): HostKeyUse | null {
  if (t.kind !== "host") return null;
  const e = t.entry;
  if (e === null || e.unavailable !== "") return null;
  if (t.layout.classCode === e.classCode && t.layout.width === e.width) return null;
  return { carrier: hostLayoutCarrier(t.layout), width: t.layout.width };
}

// HostProbe is hostProbe's result: key is the value's key in the use's class and inc the term's
// inclusivity there; empty reports a term no value of the class satisfies, drop one every value of the
// class satisfies (so it bounds nothing).
export type HostProbe = { key: Uint8Array | null; inc: boolean; empty: boolean; drop: boolean };

// hostProbe keys v, a non-NULL value of the column's type, as the source of a bound term `col op v`
// (layout-classes.md §13.7 7i item 6). A value the class holds keeps op's own inclusivity. For an
// integer class, an equality outside the range, a lower bound above it and an upper bound below it are
// empty; a lower bound below it and an upper bound above it drop. For bytes(n), an equality of another
// length is empty, and a bound b of another length moves whatever its inclusivity: a lower bound
// shorter than n to b ‖ 0x00… inclusive, a longer one to b[:n] exclusive; an upper bound shorter than n
// to b ‖ 0x00… exclusive, a longer one to b[:n] inclusive. Each keeps exactly the rows the value
// comparison keeps.
export function hostProbe(h: HostKeyUse, v: Value & { kind: "host" }, op: BinaryOp): HostProbe {
  const inc = op === "eq" || op === "ge" || op === "le";
  const lower = op === "gt" || op === "ge";
  const c = h.carrier;
  if (c === "i16" || c === "i32" || c === "i64") {
    const n = v.int ?? 0n;
    if (inRange(c, n)) return { key: encodeInt(c, n), inc, empty: false, drop: false };
    const above = n > 0n;
    if (op === "eq") return { key: null, inc, empty: true, drop: false };
    if (lower) return { key: null, inc, empty: above, drop: !above };
    return { key: null, inc, empty: !above, drop: above };
  }
  const b = v.body ?? new Uint8Array(0);
  if (c === "bytes") {
    const m = b.length;
    if (m === h.width) return { key: b.slice(), inc, empty: false, drop: false };
    if (op === "eq") return { key: null, inc, empty: true, drop: false };
    if (m < h.width) {
      const key = new Uint8Array(h.width);
      key.set(b);
      return { key, inc: lower, empty: false, drop: false };
    }
    return { key: b.slice(0, h.width), inc: !lower, empty: false, drop: false };
  }
  // varbytes: every value fits, keyed as a varbytes body.
  return { key: encodeTerminated(b), inc, empty: false, drop: false };
}

// hostFits reports whether the use's class holds v, a non-NULL value of the column's type: the only
// probe values an equality-only key (a GIN element, the scalar `=` GiST opclass) can match.
export function hostFits(h: HostKeyUse, v: Value & { kind: "host" }): boolean {
  const c = h.carrier;
  if (c === "i16" || c === "i32" || c === "i64") return v.int === undefined || inRange(c, v.int);
  if (c === "bytes") return (v.body?.length ?? 0) === h.width;
  return true;
}
