// The built-in operators' commutators and negators (builtin-registration.md §3.3 item 6), read from
// the catalog (spec/functions/catalog.toml's commutator / negator fields, registered into the
// reserved tier). They describe the built-in operators' own evaluation arms, the reserved tier's in
// every environment, so they are read once from the process-wide built-in registry
// (builtin-registration.md §2).
// The comparisons are closed (builtin-registration.md D8), but their facts are data like any other
// operator's: every place the planner turns `const op col` into `col op' const`, or `NOT (x op c)`
// into `x op'' c`, reads these tables rather than a hand-written switch. verify.rb holds every
// overload of a symbol to one commutator and one negator, so a symbol-level table is exact. Mirrors
// impl/go/operator_facts.go.

import type { BinaryOp } from "./ast.ts";
import { builtinTier } from "./reserved_tier.ts";
import { binaryOpSymbol } from "./resolve.ts";

// The binary operators with an infix symbol a catalog fact can name (every BinaryOp but and, or
// and generic).
const SYMBOL_OPS: readonly BinaryOp[] = [
  "tilde",
  "bitAnd",
  "bitOr",
  "bitXor",
  "add",
  "sub",
  "mul",
  "div",
  "mod",
  "eq",
  "ne",
  "lt",
  "gt",
  "le",
  "ge",
  "concat",
  "contains",
  "containedBy",
  "overlaps",
  "strictlyLeft",
  "strictlyRight",
  "notExtendRight",
  "notExtendLeft",
  "adjacent",
  "jsonGet",
  "jsonGetText",
  "jsonGetPath",
  "jsonGetPathText",
  "jsonHasKey",
  "jsonHasAnyKey",
  "jsonHasAllKeys",
  "jsonDeletePath",
  "jsonPathExists",
  "jsonPathMatch",
];

type OperatorFacts = {
  commutators: Map<BinaryOp, BinaryOp>;
  negators: Map<BinaryOp, BinaryOp>;
};

// Built on first use (binaryOpSymbol lives in a module that imports this one).
let facts: OperatorFacts | null = null;

function builtinOperatorFacts(): OperatorFacts {
  if (facts !== null) return facts;
  const bySymbol = new Map<string, BinaryOp>();
  for (const op of SYMBOL_OPS) bySymbol.set(binaryOpSymbol(op), op);
  const commutators = new Map<BinaryOp, BinaryOp>();
  const negators = new Map<BinaryOp, BinaryOp>();
  for (const d of builtinTier().operators) {
    if (d.arity !== 2 || d.symbol === undefined || d.symbol === "") continue;
    const op = bySymbol.get(d.symbol);
    if (op === undefined) continue;
    const c = d.commutator === "" ? undefined : bySymbol.get(d.commutator);
    if (c !== undefined) commutators.set(op, c);
    const n = d.negator === "" ? undefined : bySymbol.get(d.negator);
    if (n !== undefined) negators.set(op, n);
  }
  facts = { commutators, negators };
  return facts;
}

// commutatorOf is op's commutator: `a op b` is `b c a`. null when op has none.
export function commutatorOf(op: BinaryOp): BinaryOp | null {
  return builtinOperatorFacts().commutators.get(op) ?? null;
}

// flipCompare swaps a comparison's sense by its commutator (for `const <op> col` ⇒
// `col <commutator> const`). Every comparison has one (catalog data), so the fallback to op itself
// is never taken for them.
export function flipCompare(op: BinaryOp): BinaryOp {
  return commutatorOf(op) ?? op;
}

// negateCompare is the comparison whose result is the negation of op's for non-NULL operands: its
// catalog negator.
export function negateCompare(op: BinaryOp): BinaryOp {
  return builtinOperatorFacts().negators.get(op) ?? op;
}

// operatorSelectivityClass is a catalog operator's estimator selectivity class (estimator.md §4):
// the selectivity field of its rows under name (verify.rb holds a name to one class); "opaque" when
// the catalog has no such row. Read from the process-wide built-in registry, as the commutators are.
export function operatorSelectivityClass(name: string): string {
  for (const d of builtinTier().namedRows(name)) return d.selectivity;
  return "opaque";
}

// The pattern operators' classes, read once (estimator.md §7 "LIKE/ILIKE/regex/pattern class").
export const LIKE_SELECTIVITY = operatorSelectivityClass("like");
export const ILIKE_SELECTIVITY = operatorSelectivityClass("ilike");
export const REGEX_SELECTIVITY = operatorSelectivityClass("regex_match");
export const IREGEX_SELECTIVITY = operatorSelectivityClass("regex_imatch");
