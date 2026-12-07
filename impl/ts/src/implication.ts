// The partial-index predicate-implication prover (spec/design/indexes.md §9.1): does a query's WHERE
// (a list of filter expressions, each an AND-chain) imply a partial index's predicate? A
// deterministic, bounded subset of PostgreSQL's `predtest.c`. Sound-if-incomplete: false means "not
// proven", which only costs the index (a correct full scan + residual filter). Mirrors
// impl/rust/src/executor/implication.rs.
//
// The filter is in GLOBAL column coordinates; the predicate is table-local and is matched shifted by
// `offset` (the relation's global column base), exactly as rexprEqShifted does.

import type { BinaryOp } from "./ast.ts";
import { Decimal } from "./decimal.ts";
import { flipCmp, type RExpr, rexprEqShifted } from "./executor.ts";
import { paramValue } from "./plan_params.ts";
import { BYTEA_HOST, type HostValue, hostCmp } from "./host_type.ts";
import { compareTextC, type Value } from "./value.ts";

// The prover's step budget (indexes.md §9.1): every invocation of one of its six procedures consumes
// one step, and an exhausted budget answers "not proven".
const IMPLICATION_STEP_BUDGET = 10_000;
// The largest `x = ANY(array)` premise the prover expands (PostgreSQL's MAX_SAOP_ARRAY_SIZE).
const IMPLICATION_MAX_ARRAY = 100;

type CmpOp = "eq" | "ne" | "lt" | "le" | "gt" | "ge";

function asCmpOp(op: BinaryOp): CmpOp | null {
  switch (op) {
    case "eq":
    case "ne":
    case "lt":
    case "le":
    case "gt":
    case "ge":
      return op;
    default:
      return null;
  }
}

// filtersImplyPredicate: does the conjunction of filters imply the partial-index predicate pred
// (indexes.md §9.1)?
export function filtersImplyPredicate(filters: RExpr[], pred: RExpr, offset: number): boolean {
  const conjuncts: RExpr[] = [];
  for (const f of filters) flattenAnd(f, conjuncts);
  const prover = new Prover(offset);
  return prover.impliedByConjuncts(conjuncts, pred);
}

// filterImpliesPredicate is the single-filter form of filtersImplyPredicate.
export function filterImpliesPredicate(filter: RExpr, pred: RExpr, offset: number): boolean {
  return filtersImplyPredicate([filter], pred, offset);
}

// predicateRejectsNull reports whether pred (table-local) is NULL-rejecting (indexes.md §9.3): never
// TRUE for a row whose every column is NULL, as for a NULL-extended outer-join row. A syntactic,
// conservative test.
export function predicateRejectsNull(pred: RExpr): boolean {
  const bare = (e: RExpr): boolean => e.kind === "column";
  switch (pred.kind) {
    case "and":
      return predicateRejectsNull(pred.lhs) || predicateRejectsNull(pred.rhs);
    case "or":
      return predicateRejectsNull(pred.lhs) && predicateRejectsNull(pred.rhs);
    case "inList":
      return pred.operands.every(predicateRejectsNull);
    case "compare":
      return bare(pred.lhs) || bare(pred.rhs);
    case "isNull":
      return pred.negated && bare(pred.operand);
    case "column":
      return true;
    case "not":
      return bare(pred.operand);
    case "quantified":
      return !pred.all && bare(pred.lhs);
    case "like":
    case "regex":
      return bare(pred.lhs);
    default:
      return false;
  }
}

function flattenAnd(e: RExpr, out: RExpr[]): void {
  if (e.kind === "and") {
    flattenAnd(e.lhs, out);
    flattenAnd(e.rhs, out);
  } else {
    out.push(e);
  }
}

// A comparison constant the prover can order: one scalar family, compared within its own variant
// (and integer against decimal, by value).
type ProverConst =
  | { kind: "int"; v: bigint }
  | { kind: "text"; v: string }
  | { kind: "decimal"; v: Decimal }
  | { kind: "date"; v: bigint }
  | { kind: "time"; v: bigint }
  | { kind: "timestamp"; v: bigint }
  | { kind: "timestamptz"; v: bigint }
  | { kind: "bool"; v: boolean }
  // A host type's constant, ordered by its class within its own type (layout-classes.md §13.1): an
  // integer class numerically, a bytes class by its body.
  | { kind: "host"; v: HostValue };

function constFromRExpr(e: RExpr): ProverConst | null {
  switch (e.kind) {
    case "constInt":
      return { kind: "int", v: e.value };
    case "constText":
      return { kind: "text", v: e.value };
    case "constDecimal":
      return { kind: "decimal", v: e.value };
    case "constDate":
      return { kind: "date", v: e.value };
    case "constTime":
      return { kind: "time", v: e.value };
    case "constTimestamp":
      return { kind: "timestamp", v: e.value };
    case "constTimestamptz":
      return { kind: "timestamptz", v: e.value };
    case "constBool":
      return { kind: "bool", v: e.value };
    case "constHost":
      return hostConst(e.value);
    default:
      return null;
  }
}

function constFromValue(v: Value): ProverConst | null {
  switch (v.kind) {
    case "int":
      return { kind: "int", v: v.int };
    case "text":
      return { kind: "text", v: v.text };
    case "decimal":
      return { kind: "decimal", v: v.dec };
    case "date":
      return { kind: "date", v: v.days };
    case "time":
      return { kind: "time", v: v.micros };
    case "timestamp":
      return { kind: "timestamp", v: v.micros };
    case "timestamptz":
      return { kind: "timestamptz", v: v.micros };
    case "bool":
      return { kind: "bool", v: v.value };
    case "host":
      return hostConst(v);
    default:
      return null;
  }
}

// hostConst is a host value's prover constant. A custom-key value's bytes are not its order, and a
// non-comparable one has none (host-types.md §2.3): no prover constant.
function hostConst(v: HostValue): ProverConst | null {
  // A bytea constant is no prover constant, as before bytea was a preloaded type (a pin all cores
  // share; layout-classes.md §13.7).
  if (v.entry === BYTEA_HOST) return null;
  if (v.body !== undefined && v.entry !== undefined && (v.entry.customKey || !v.entry.comparable))
    return null;
  return { kind: "host", v };
}

function sign(n: number): number {
  return n < 0 ? -1 : n > 0 ? 1 : 0;
}

function cmpBig(a: bigint, b: bigint): number {
  return a < b ? -1 : a > b ? 1 : 0;
}

// The order of two constants of the same family, or of an integer and a decimal (by value, exactly);
// null across any other pair of families (never compared).
function constCmp(a: ProverConst, b: ProverConst): number | null {
  if (a.kind === "int" && b.kind === "decimal") return sign(Decimal.fromBigInt(a.v).cmpValue(b.v));
  if (a.kind === "decimal" && b.kind === "int") return sign(a.v.cmpValue(Decimal.fromBigInt(b.v)));
  if (a.kind !== b.kind) return null;
  switch (a.kind) {
    case "int":
    case "date":
    case "time":
    case "timestamp":
    case "timestamptz":
      return cmpBig(a.v, b.v as bigint);
    case "text":
      return sign(compareTextC(a.v, b.v as string));
    case "decimal":
      return sign(a.v.cmpValue(b.v as Decimal));
    case "bool": {
      const x = a.v ? 1 : 0;
      const y = (b.v as boolean) ? 1 : 0;
      return x - y;
    }
    case "host": {
      const y = b.v as HostValue;
      return a.v.type === y.type ? sign(hostCmp(a.v, y)) : null;
    }
  }
}

// Where a premise atom's constant comes from: a literal, a bound parameter $N read only when the
// comparison needs its value (estimator.md §6.1), or the true / false of a bare boolean atom.
type ConstSrc =
  | { kind: "lit"; e: RExpr }
  | { kind: "param"; index: number }
  | { kind: "bool"; v: boolean };

function constSrcOf(e: RExpr): ConstSrc | null {
  if (e.kind === "param") return { kind: "param", index: e.index };
  return constFromRExpr(e) !== null ? { kind: "lit", e } : null;
}

// readConst is the constant; a parameter reads its bound value (null in a probe frame, which marks
// the statement parameter-sensitive, and for a NULL or non-prover value).
function readConst(src: ConstSrc): ProverConst | null {
  switch (src.kind) {
    case "lit":
      return constFromRExpr(src.e);
    case "bool":
      return { kind: "bool", v: src.v };
    case "param": {
      const v = paramValue(src.index);
      return v === null ? null : constFromValue(v);
    }
  }
}

// A comparison atom `operand op value` (indexes.md §9.1): a comparison with a prover constant or a
// parameter on one side (normalized to the right, the operator flipped when it is on the left; the
// right side tried first), NOT of one (the operator negated), a bare column (`col = true`), or NOT of
// a bare column (`col = false`). cOrder is whether the comparison carried no collation — only then
// may an ordering operator take part in a proof.
type Atom = { operand: RExpr; op: CmpOp; value: ConstSrc; cOrder: boolean };

function comparisonAtom(w: RExpr): Atom | null {
  switch (w.kind) {
    case "compare": {
      const op = asCmpOp(w.op);
      if (op === null) return null;
      const cOrder = w.collation === null;
      const r = constSrcOf(w.rhs);
      if (r !== null) return { operand: w.lhs, op, value: r, cOrder };
      const l = constSrcOf(w.lhs);
      if (l !== null) return { operand: w.rhs, op: flipCmp(op) as CmpOp, value: l, cOrder };
      return null;
    }
    case "column":
      return { operand: w, op: "eq", value: { kind: "bool", v: true }, cOrder: true };
    case "not": {
      const inner = w.operand;
      if (inner.kind === "column") {
        return { operand: inner, op: "eq", value: { kind: "bool", v: false }, cOrder: true };
      }
      if (inner.kind === "compare") {
        const a = comparisonAtom(inner);
        return a === null ? null : { ...a, op: negateCmp(a.op) };
      }
      return null;
    }
    default:
      return null;
  }
}

// negateCmp is the operator whose result is the negation of op's for non-NULL operands.
function negateCmp(op: CmpOp): CmpOp {
  switch (op) {
    case "eq":
      return "ne";
    case "ne":
      return "eq";
    case "lt":
      return "ge";
    case "le":
      return "gt";
    case "gt":
      return "le";
    case "ge":
      return "lt";
  }
}

// Does `x op1 c1` (TRUE) imply `x op2 c2`, given ord = cmp(c1, c2)? PostgreSQL's btree implication
// table (predtest.c BT_implic_table), over a total order.
function comparisonImplies(op1: CmpOp, op2: CmpOp, ord: number): boolean {
  switch (op1) {
    case "eq":
      switch (op2) {
        case "eq":
          return ord === 0;
        case "ne":
          return ord !== 0;
        case "lt":
          return ord < 0;
        case "le":
          return ord <= 0;
        case "gt":
          return ord > 0;
        case "ge":
          return ord >= 0;
      }
      return false;
    case "lt":
      return (op2 === "lt" || op2 === "le" || op2 === "ne") && ord <= 0;
    case "le":
      if (op2 === "lt" || op2 === "ne") return ord < 0;
      if (op2 === "le") return ord <= 0;
      return false;
    case "gt":
      return (op2 === "gt" || op2 === "ge" || op2 === "ne") && ord >= 0;
    case "ge":
      if (op2 === "gt" || op2 === "ne") return ord > 0;
      if (op2 === "ge") return ord >= 0;
      return false;
    case "ne":
      return op2 === "ne" && ord === 0;
  }
}

// Does `x op1 c1` (TRUE) make `x op2 c2` FALSE, given ord = cmp(c1, c2)? PostgreSQL's btree
// refutation table (predtest.c BT_refute_table): x is non-NULL, so the predicate is FALSE exactly
// when it is not TRUE.
function comparisonRefutes(op1: CmpOp, op2: CmpOp, ord: number): boolean {
  switch (op1) {
    case "eq":
      return !comparisonImplies("eq", op2, ord);
    case "lt":
      return (op2 === "eq" || op2 === "ge" || op2 === "gt") && ord <= 0;
    case "le":
      if (op2 === "eq" || op2 === "ge") return ord < 0;
      if (op2 === "gt") return ord <= 0;
      return false;
    case "gt":
      return (op2 === "lt" || op2 === "le" || op2 === "eq") && ord >= 0;
    case "ge":
      if (op2 === "lt") return ord >= 0;
      if (op2 === "le" || op2 === "eq") return ord > 0;
      return false;
    case "ne":
      return op2 === "eq" && ord === 0;
  }
}

// mentions reports whether the prover's descent through p (AND / OR / NOT / IN-list / comparison /
// NULL test) reaches a sub-expression structurally equal to x — the gate before a parameter premise
// is read: without such an atom no proof could use the value.
function mentions(p: RExpr, x: RExpr, offset: number): boolean {
  if (rexprEqShifted(x, p, offset)) return true;
  switch (p.kind) {
    case "and":
    case "or":
      return mentions(p.lhs, x, offset) || mentions(p.rhs, x, offset);
    case "inList":
      return p.operands.some((o) => mentions(o, x, offset));
    case "not":
      return mentions(p.operand, x, offset);
    case "compare":
      return rexprEqShifted(x, p.lhs, offset) || rexprEqShifted(x, p.rhs, offset);
    case "isNull":
      return rexprEqShifted(x, p.operand, offset);
    default:
      return false;
  }
}

// premiseValue is a premise's constant, read for a proof against p: a parameter is read only when p
// mentions the premise's operand.
function premiseValue(a: Atom, p: RExpr, offset: number): ProverConst | null {
  if (a.value.kind === "param" && !mentions(p, a.operand, offset)) return null;
  return readConst(a.value);
}

// The elements of a constant array premise, at most IMPLICATION_MAX_ARRAY (null for a NULL element);
// null when any other element is not a prover constant.
function arrayElems(elements: Value[]): (ProverConst | null)[] | null {
  if (elements.length > IMPLICATION_MAX_ARRAY) return null;
  const out: (ProverConst | null)[] = [];
  for (const v of elements) {
    if (v.kind === "null") {
      out.push(null);
    } else {
      const c = constFromValue(v);
      if (c === null) return null;
      out.push(c);
    }
  }
  return out;
}

type AnyPremise = { operand: RExpr; elems: (ProverConst | null)[]; cOrder: boolean };

class Prover {
  private readonly offset: number;
  private steps: number;

  constructor(offset: number) {
    this.offset = offset;
    this.steps = IMPLICATION_STEP_BUDGET;
  }

  private tick(): boolean {
    if (this.steps === 0) return false;
    this.steps--;
    return true;
  }

  // Procedure 1 — the filter's top-level conjunct list ws implies p.
  impliedByConjuncts(ws: RExpr[], p: RExpr): boolean {
    if (!this.tick()) return false;
    if (p.kind === "and") {
      return this.impliedByConjuncts(ws, p.lhs) && this.impliedByConjuncts(ws, p.rhs);
    }
    for (const w of ws) {
      if (this.clauseImplies(w, p)) return true;
    }
    if (p.kind === "or") {
      return this.impliedByConjuncts(ws, p.lhs) || this.impliedByConjuncts(ws, p.rhs);
    }
    if (p.kind === "inList") return p.operands.some((o) => this.impliedByConjuncts(ws, o));
    if (p.kind === "not") return this.refutedByConjuncts(ws, p.operand);
    return false;
  }

  // Procedure 1′ — the filter's top-level conjunct list ws makes q FALSE, so implies NOT q
  // (PostgreSQL pushes NOT down before proving; this is that push, taken lazily).
  private refutedByConjuncts(ws: RExpr[], q: RExpr): boolean {
    if (!this.tick()) return false;
    if (q.kind === "or") {
      return this.refutedByConjuncts(ws, q.lhs) && this.refutedByConjuncts(ws, q.rhs);
    }
    if (q.kind === "inList") return q.operands.every((o) => this.refutedByConjuncts(ws, o));
    for (const w of ws) {
      if (this.clauseRefutes(w, q)) return true;
    }
    if (q.kind === "and") {
      return this.refutedByConjuncts(ws, q.lhs) || this.refutedByConjuncts(ws, q.rhs);
    }
    if (q.kind === "not") return this.impliedByConjuncts(ws, q.operand);
    return false;
  }

  // Procedure 2 — one filter clause w implies p.
  private clauseImplies(w: RExpr, p: RExpr): boolean {
    if (!this.tick()) return false;
    if (rexprEqShifted(w, p, this.offset)) return true;
    if (p.kind === "and") return this.clauseImplies(w, p.lhs) && this.clauseImplies(w, p.rhs);
    if (w.kind === "or") return this.clauseImplies(w.lhs, p) && this.clauseImplies(w.rhs, p);
    if (w.kind === "inList") return w.operands.every((o) => this.clauseImplies(o, p));
    if (w.kind === "and") return this.clauseImplies(w.lhs, p) || this.clauseImplies(w.rhs, p);
    const anyPremise = this.anyArrayPremise(w, p);
    if (anyPremise !== null) {
      // `x = ANY(array)` is TRUE only when x equals some non-NULL element, so it implies p iff every
      // non-NULL element's `x = e` does (and at least one element is non-NULL).
      let any = false;
      for (const value of anyPremise.elems) {
        if (value === null) continue;
        any = true;
        if (!this.atomImplies(anyPremise.operand, "eq", value, anyPremise.cOrder, p)) return false;
      }
      return any;
    }
    if (p.kind === "or" && (this.clauseImplies(w, p.lhs) || this.clauseImplies(w, p.rhs))) {
      return true;
    }
    if (p.kind === "inList" && p.operands.some((o) => this.clauseImplies(w, o))) return true;
    if (p.kind === "not" && this.clauseRefutes(w, p.operand)) return true;
    const a = comparisonAtom(w);
    if (a === null) return false;
    const value = premiseValue(a, p, this.offset);
    return value !== null && this.atomImplies(a.operand, a.op, value, a.cOrder, p);
  }

  // Procedure 3 — a premise atom `x op1 c1` implies p.
  private atomImplies(x: RExpr, op1: CmpOp, c1: ProverConst, cOrder1: boolean, p: RExpr): boolean {
    if (!this.tick()) return false;
    switch (p.kind) {
      case "and":
        return (
          this.atomImplies(x, op1, c1, cOrder1, p.lhs) &&
          this.atomImplies(x, op1, c1, cOrder1, p.rhs)
        );
      case "or":
        return (
          this.atomImplies(x, op1, c1, cOrder1, p.lhs) ||
          this.atomImplies(x, op1, c1, cOrder1, p.rhs)
        );
      case "inList":
        return p.operands.some((o) => this.atomImplies(x, op1, c1, cOrder1, o));
      case "isNull":
        // A TRUE comparison with a non-NULL scalar constant has a non-NULL operand.
        if (p.negated) return rexprEqShifted(x, p.operand, this.offset);
        break;
      case "not":
        return this.atomRefutes(x, op1, c1, cOrder1, p.operand);
    }
    return this.atomCompare(x, op1, c1, cOrder1, p, comparisonImplies);
  }

  // The comparison step shared by procedures 3 and 5: p is a comparison atom `y op2 c2` on the
  // premise's operand, with an ordering operator only between uncollated comparisons, and
  // table(op1, op2, cmp(c1, c2)).
  private atomCompare(
    x: RExpr,
    op1: CmpOp,
    c1: ProverConst,
    cOrder1: boolean,
    p: RExpr,
    table: (op1: CmpOp, op2: CmpOp, ord: number) => boolean,
  ): boolean {
    const b = comparisonAtom(p);
    if (b === null) return false;
    if (!rexprEqShifted(x, b.operand, this.offset)) return false;
    const ordering = (op: CmpOp): boolean => op !== "eq" && op !== "ne";
    if ((ordering(op1) || ordering(b.op)) && !(cOrder1 && b.cOrder)) return false;
    // The predicate is stored DDL: its constants are literals, never parameters.
    const c2 = readConst(b.value);
    if (c2 === null) return false;
    const ord = constCmp(c1, c2);
    return ord !== null && table(op1, b.op, ord);
  }

  // Procedure 4 — one filter clause w makes q FALSE (strong refutation, so w implies NOT q).
  private clauseRefutes(w: RExpr, q: RExpr): boolean {
    if (!this.tick()) return false;
    if (q.kind === "or") return this.clauseRefutes(w, q.lhs) && this.clauseRefutes(w, q.rhs);
    if (q.kind === "inList") return q.operands.every((o) => this.clauseRefutes(w, o));
    if (q.kind === "and") return this.clauseRefutes(w, q.lhs) || this.clauseRefutes(w, q.rhs);
    if (w.kind === "and") return this.clauseRefutes(w.lhs, q) || this.clauseRefutes(w.rhs, q);
    if (w.kind === "or") return this.clauseRefutes(w.lhs, q) && this.clauseRefutes(w.rhs, q);
    if (w.kind === "inList") return w.operands.every((o) => this.clauseRefutes(o, q));
    // `NOT r` TRUE makes r FALSE.
    if (w.kind === "not" && rexprEqShifted(w.operand, q, this.offset)) return true;
    // `x IS NULL` and `x IS NOT NULL` make each other FALSE.
    if (
      w.kind === "isNull" &&
      q.kind === "isNull" &&
      w.negated !== q.negated &&
      rexprEqShifted(w.operand, q.operand, this.offset)
    ) {
      return true;
    }
    const anyPremise = this.anyArrayPremise(w, q);
    if (anyPremise !== null) {
      let any = false;
      for (const value of anyPremise.elems) {
        if (value === null) continue;
        any = true;
        if (!this.atomRefutes(anyPremise.operand, "eq", value, anyPremise.cOrder, q)) return false;
      }
      return any;
    }
    if (q.kind === "not" && this.clauseImplies(w, q.operand)) return true;
    const a = comparisonAtom(w);
    if (a === null) return false;
    const value = premiseValue(a, q, this.offset);
    return value !== null && this.atomRefutes(a.operand, a.op, value, a.cOrder, q);
  }

  // Procedure 5 — a premise atom `x op1 c1` makes q FALSE.
  private atomRefutes(x: RExpr, op1: CmpOp, c1: ProverConst, cOrder1: boolean, q: RExpr): boolean {
    if (!this.tick()) return false;
    switch (q.kind) {
      case "or":
        return (
          this.atomRefutes(x, op1, c1, cOrder1, q.lhs) &&
          this.atomRefutes(x, op1, c1, cOrder1, q.rhs)
        );
      case "inList":
        return q.operands.every((o) => this.atomRefutes(x, op1, c1, cOrder1, o));
      case "and":
        return (
          this.atomRefutes(x, op1, c1, cOrder1, q.lhs) ||
          this.atomRefutes(x, op1, c1, cOrder1, q.rhs)
        );
      case "isNull":
        // The premise's operand is non-NULL.
        if (!q.negated) return rexprEqShifted(x, q.operand, this.offset);
        break;
      case "not":
        return this.atomImplies(x, op1, c1, cOrder1, q.operand);
    }
    return this.atomCompare(x, op1, c1, cOrder1, q, comparisonRefutes);
  }

  // `x = ANY(array)` over a constant array — or a bound array parameter, read only when p mentions x
  // — of at most IMPLICATION_MAX_ARRAY elements, as its operand and the elements (null for a NULL
  // element, which never makes the ANY TRUE; any other non-prover element makes the whole premise
  // unusable), plus whether the quantifier carried no collation.
  private anyArrayPremise(w: RExpr, p: RExpr): AnyPremise | null {
    if (w.kind !== "quantified" || w.op !== "eq" || w.all || w.rowWise) return null;
    const lhs = w.lhs;
    const array = w.array;
    let out: (ProverConst | null)[];
    if (array.kind === "constArray") {
      if (array.value.kind !== "array") return null;
      const elems = arrayElems(array.value.elements);
      if (elems === null) return null;
      out = elems;
    } else if (array.kind === "param") {
      if (!mentions(p, lhs, this.offset)) return null;
      const v = paramValue(array.index);
      if (v === null || v.kind !== "array") return null;
      const elems = arrayElems(v.elements);
      if (elems === null) return null;
      out = elems;
    } else if (array.kind === "array" && !array.nested) {
      if (array.elements.length > IMPLICATION_MAX_ARRAY) return null;
      out = [];
      for (const e of array.elements) {
        if (e.kind === "constNull") {
          out.push(null);
        } else if (e.kind === "param") {
          if (!mentions(p, lhs, this.offset)) return null;
          const v = paramValue(e.index);
          if (v === null) return null;
          if (v.kind === "null") {
            out.push(null);
          } else {
            const c = constFromValue(v);
            if (c === null) return null;
            out.push(c);
          }
        } else {
          const c = constFromRExpr(e);
          if (c === null) return null;
          out.push(c);
        }
      }
    } else {
      return null;
    }
    return { operand: lhs, elems: out, cOrder: w.collation === null };
  }
}
