// Host type modifiers (spec/design/host-types.md §2.5, layout-classes.md §13.5; mirrors
// impl/go/host_typmod.go). A type registered with a `typmod` takes PostgreSQL's typmod: `bounded(3)`
// runs typmod_in over the written modifiers to an int32, which a declared use records in its type (the
// host Type's `typmod`, persisted in the descriptor, §8) and an expression carries in its Typmod
// (`host`). typmod_apply coerces a value to it where PostgreSQL applies a length coercion: a store
// into a column, field, domain base or array element declared with it (explicit false), and an
// explicit cast or typed literal naming it (explicit true, the hostTypmod node). Comparison,
// unification and matching ignore it.

import type { TypeMod } from "./ast.ts";
import type { Meter } from "./cost.ts";
import { COSTS } from "./costs.ts";
import { arrayElementTypmod } from "./eval_ops.ts";
import { EngineError, engineError } from "./errors.ts";
import type { RExpr } from "./executor.ts";
import { type HostTypeEntry, hostIntValueOf, hostValueOf } from "./host_type.ts";
import type { Typmod } from "./resolve.ts";
import type { InputZone } from "./timezone.ts";
import { type DecimalTypmod, type TemporalTypmod, type Type, withHostTypmod } from "./types.ts";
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
  const mods: bigint[] = [];
  if (tm.precision !== null) mods.push(tm.precision);
  if (tm.scale !== null) mods.push(tm.scale);
  let v: number;
  try {
    v = e.typmodIn!(mods);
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
  if (e.isInt) {
    if (e.intTypmodApply === null || v.body !== undefined) throw e.unavailableErr();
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
