// Layout classes (spec/design/layout-classes.md §3): the hand-written questions the engine asks of a
// scalar type's class. The class set and each built-in type's class are shared data
// (spec/types/layout_classes.toml, scalars.toml → layout_gen.ts); nothing here lists type names.
// Where a capability's consumer still admits fewer types than its class rule, the exception is
// written at that consumer by CLASS, with the §3 row that would lift it. Mirrors impl/go/layout.go.
//
// This module imports types.ts for types only: types.ts derives its key widths from here, so a
// runtime import back would be a module cycle.

import {
  LAYOUT_CLASSES,
  type LayoutClass,
  type LayoutClassInfo,
  RULE_CLASS,
  RULE_NONE,
  SCALAR_LAYOUTS,
  type ScalarLayoutRow,
  WIDTH_PARAM,
} from "./layout_gen.ts";
import type { ScalarType } from "./types.ts";

export type { LayoutClass } from "./layout_gen.ts";

// Each built-in scalar's layout row and class, and the two widths resolved once, keyed by the
// canonical name (a ScalarType IS its canonical name). Built from SCALAR_LAYOUTS; the spec-constants
// test checks every scalar has a row. Flat lookups: the value codec reads these widths per value.
const LAYOUT_ROW = new Map<string, ScalarLayoutRow>();
const CLASS_INFO = new Map<string, LayoutClassInfo>();
const BODY_WIDTH = new Map<string, number>();
const KEY_WIDTH = new Map<string, number>();

// layoutWidth resolves a class width sentinel against the type's class parameter: a positive
// constant, or 0 when variable (or set by the column's typmod).
function layoutWidth(w: number, param: number): number {
  if (w > 0) return w;
  if (w === WIDTH_PARAM) return param;
  return 0;
}

function setLayoutRow(row: ScalarLayoutRow): void {
  const info = LAYOUT_CLASSES.find((c) => c.name === row.class);
  if (info === undefined) throw new Error(`layout_gen.ts names an unknown class ${row.class}`);
  LAYOUT_ROW.set(row.id, row);
  CLASS_INFO.set(row.id, info);
  const body = layoutWidth(info.bodyWidth, row.param);
  const key = layoutWidth(info.keyWidth, row.param);
  BODY_WIDTH.set(row.id, body);
  KEY_WIDTH.set(row.id, key);
}

// A built-in type with no scalar member (uuid, bytea, json, jsonb, interval, …) keeps its row here under its own
// name, read only by its entry; its uses store through its class's carrier (builtin-registration.md
// §3.6 item 5), whose rows below are the classes' own, with the class's rules and no type.
for (const row of SCALAR_LAYOUTS) setLayoutRow(row);
for (const [id, cls, param, category] of [
  ["bytes", "bytes", 16, "U"],
  ["varbytes", "varbytes", 0, "U"],
  ["jsonbcarrier", "jsonb", 0, "U"],
  ["intervalcarrier", "interval", 0, "T"],
] as const) {
  setLayoutRow({
    id,
    class: cls,
    param,
    equality: RULE_CLASS,
    order: RULE_CLASS,
    key: RULE_CLASS,
    category,
    preferred: false,
    family: "",
    role: false,
    aliases: [],
  });
}

// scalarLayout returns this scalar's layout row, or undefined for a name with none.
export function scalarLayout(t: ScalarType): ScalarLayoutRow | undefined {
  return LAYOUT_ROW.get(t);
}

// classBodyWidth is the stored body's constant width in bytes, 0 when the class is variable-width
// (a decimal's fixed slot is the column's, not the type's — ColType.fixedDec).
export function classBodyWidth(t: ScalarType): number {
  return BODY_WIDTH.get(t) ?? 0;
}

// classKeyWidth is the key image's constant width in bytes, 0 when variable.
export function classKeyWidth(t: ScalarType): number {
  return KEY_WIDTH.get(t) ?? 0;
}

// keyIsBodyFixed reports a class whose key bytes ARE the stored body at a constant width (bool,
// int*, bytes(n)): a key column is derivable from the key (the elided primary-key column), and the
// scalar `=` GiST opclass compares it bytewise (gist.md §6).
export function keyIsBodyFixed(t: ScalarType): boolean {
  const ci = CLASS_INFO.get(t);
  return (ci?.keyIsBody ?? false) && classKeyWidth(t) > 0;
}

// classInteger reports an integer class (int16/int32/int64): the base-plus-offset regions read the
// body as an integer.
export function classInteger(t: ScalarType): boolean {
  return CLASS_INFO.get(t)?.integer ?? false;
}

// classNumeric reports a class whose values histogram interpolation treats as points on a line
// (statistics.md §6.2): the integer classes and decimal.
export function classNumeric(t: ScalarType): boolean {
  return CLASS_INFO.get(t)?.numeric ?? false;
}

// classString reports a class whose values are byte strings (varbytes): the dictionary region and
// the variable-width span directory serve it.
export function classString(t: ScalarType): boolean {
  return CLASS_INFO.get(t)?.string ?? false;
}

// classVariable reports a variable-width body (large values may overflow and compress). A decimal is
// variable here; its column's fixed slot, when it has one, is the caller's to check.
// (A bytes(n) class is fixed at its parameter: the resolved width is read, not the sentinel.)
export function classVariable(t: ScalarType): boolean {
  return LAYOUT_ROW.has(t) && classBodyWidth(t) === 0;
}

// hasEquality reports a type with an equality at all (json and jsonpath have none).
export function hasEquality(t: ScalarType): boolean {
  const row = LAYOUT_ROW.get(t);
  return row !== undefined && row.equality !== RULE_NONE;
}

// usesClassEquality reports a type whose equality is its class's own: for a class with byte
// equality, byte identity of the stored body (the stored-bytes `=` predicate).
export function usesClassEquality(t: ScalarType): boolean {
  const row = LAYOUT_ROW.get(t);
  return row !== undefined && row.equality === RULE_CLASS;
}

// isClass reports whether this scalar's class is c.
export function isClass(t: ScalarType, c: LayoutClass): boolean {
  return LAYOUT_ROW.get(t)?.class === c;
}
